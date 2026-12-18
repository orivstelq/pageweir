package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"unicode/utf8"
)

const maxLength = int64(2 << 30)
const maxAdded = int64(64 << 20)
const maxPieces = 8192
const maxHistory = 128

type Piece struct {
	add            bool
	offset, length int64
}

type Edit struct {
	at                int64
	before, after     []Piece
	removed, inserted int64
	prior, next       uint64
}

type Buffer struct {
	name                         string
	root                         *os.Root
	source, additions            *os.File
	sourceVersion, targetVersion FileVersion
	pieces                       []Piece
	ends                         []int64
	size, appended, cursor       int64
	memory                       int
	undo, redo                   []Edit
	state, serial, savedState    uint64
}

func (b *Buffer) dirty() bool { return b.state != b.savedState }

func openBuffer(path string, budget int) (*Buffer, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(filepath.Dir(abs))
	if err != nil {
		return nil, err
	}
	name := filepath.Base(abs)
	file, version, err := openFile(root, name)
	if err != nil {
		root.Close()
		return nil, err
	}
	if version.Size > maxLength {
		file.Close()
		root.Close()
		return nil, errors.New("file exceeds the 2 GiB supported limit")
	}
	edits, err := os.CreateTemp("", "pageweir-edits-")
	if err != nil {
		file.Close()
		root.Close()
		return nil, err
	}
	if err := os.Remove(edits.Name()); err != nil {
		edits.Close()
		file.Close()
		root.Close()
		return nil, err
	}
	b := &Buffer{name: name, root: root, source: file, additions: edits, sourceVersion: version, targetVersion: version, memory: budget}
	if version.Size > 0 {
		b.pieces = []Piece{{offset: 0, length: version.Size}}
	}
	b.index()
	return b, nil
}

func (b *Buffer) close() error {
	return errors.Join(b.additions.Close(), b.source.Close(), b.root.Close())
}

func (b *Buffer) index() {
	b.ends = make([]int64, 0, len(b.pieces))
	b.size = 0
	for _, p := range b.pieces {
		b.size += p.length
		b.ends = append(b.ends, b.size)
	}
}

func (b *Buffer) findPiece(at int64) (int, int64) {
	i := sort.Search(len(b.ends), func(i int) bool { return b.ends[i] > at })
	if i == 0 {
		return i, 0
	}
	return i, b.ends[i-1]
}

func (b *Buffer) read(dst []byte, at int64) (int, error) {
	if at < 0 || at > b.size {
		return 0, errors.New("offset outside document")
	}
	if len(dst) == 0 {
		return 0, nil
	}
	index, start := b.findPiece(at)
	copied := 0
	for index < len(b.pieces) && len(dst) > 0 {
		piece := b.pieces[index]
		source := b.source
		if piece.add {
			source = b.additions
		}
		offset := at - start
		n := min(int64(len(dst)), piece.length-offset)
		got, err := source.ReadAt(dst[:n], piece.offset+offset)
		copied += got
		if err != nil {
			return copied, err
		}
		at += n
		start += piece.length
		index++
		dst = dst[n:]
	}
	if len(dst) != 0 {
		return copied, io.EOF
	}
	return copied, nil
}

func (b *Buffer) unchangedSource() error {
	st, err := b.source.Stat()
	if err != nil {
		return err
	}
	if fileVersion(st) != b.sourceVersion {
		return errors.New("source changed while the document was open")
	}
	return nil
}

func (b *Buffer) boundary(at int64) bool {
	if at < 0 || at > b.size {
		return false
	}
	if at == b.size {
		return true
	}
	var value [1]byte
	_, err := b.read(value[:], at)
	return err == nil && utf8.RuneStart(value[0])
}

func (b *Buffer) seek(at int64) error {
	if err := b.unchangedSource(); err != nil {
		return err
	}
	if !b.boundary(at) {
		return errors.New("offset is outside the file or splits a UTF-8 sequence")
	}
	b.cursor = at
	return nil
}

func (b *Buffer) motion(delta int) error {
	if err := b.unchangedSource(); err != nil {
		return err
	}
	at := b.cursor
	var sample [utf8.UTFMax]byte
	for i := 0; i < max(delta, -delta); i++ {
		if delta > 0 {
			n, err := b.read(sample[:], at)
			if err != nil && !errors.Is(err, io.EOF) {
				return err
			}
			if n == 0 {
				break
			}
			value, size := utf8.DecodeRune(sample[:n])
			if value == utf8.RuneError && size == 1 {
				return errors.New("invalid UTF-8 at cursor")
			}
			at += int64(size)
		} else {
			if at == 0 {
				break
			}
			length := min(int64(utf8.UTFMax), at)
			if _, err := b.read(sample[:length], at-length); err != nil {
				return err
			}
			value, size := utf8.DecodeLastRune(sample[:length])
			if value == utf8.RuneError && size == 1 {
				return errors.New("invalid UTF-8 before cursor")
			}
			at -= int64(size)
		}
	}
	b.cursor = at
	return nil
}

func (b *Buffer) cut(start, end int64) []Piece {
	result := []Piece{}
	i, at := b.findPiece(start)
	for i < len(b.pieces) && at < end {
		piece := b.pieces[i]
		from, to := max(0, start-at), min(piece.length, end-at)
		if from < to {
			result = append(result, Piece{piece.add, piece.offset + from, to - from})
		}
		at += piece.length
		i++
	}
	return result
}

func compress(pieces []Piece) []Piece {
	result := pieces[:0]
	for _, p := range pieces {
		if len(result) > 0 {
			last := &result[len(result)-1]
			if last.add == p.add && last.offset+last.length == p.offset {
				last.length += p.length
				continue
			}
		}
		result = append(result, p)
	}
	return result
}

func (b *Buffer) patched(at, remove int64, added []Piece) []Piece {
	pieces := append(b.cut(0, at), added...)
	return compress(append(pieces, b.cut(at+remove, b.size)...))
}

func (b *Buffer) edit(remove int64, text string) error {
	if err := b.unchangedSource(); err != nil {
		return err
	}
	if remove < 0 || remove > b.size-b.cursor || !b.boundary(b.cursor+remove) {
		return errors.New("deletion is outside the file or splits a UTF-8 sequence")
	}
	if !utf8.ValidString(text) || len(text) > 65536 {
		return errors.New("insertion requires valid UTF-8 and at most 64 KiB")
	}
	count := int64(len(text))
	if b.size-remove+count > maxLength || b.appended+count > maxAdded {
		return errors.New("document or edit storage limit reached")
	}
	if remove == 0 && count == 0 {
		return nil
	}
	e := Edit{at: b.cursor, before: b.cut(b.cursor, b.cursor+remove), removed: remove, inserted: count}
	if count > 0 {
		e.after = []Piece{{true, b.appended, count}}
	}
	updated := b.patched(e.at, e.removed, e.after)
	if len(updated) > maxPieces {
		return errors.New("piece limit reached; save and reopen the file")
	}
	if count > 0 {
		if _, err := b.additions.WriteAt([]byte(text), b.appended); err != nil {
			return err
		}
		b.appended += count
	}
	b.pieces = updated
	b.index()
	b.cursor = e.at + count
	b.serial++
	e.prior, e.next = b.state, b.serial
	b.state = e.next
	b.redo = nil
	b.undo = append(b.undo, e)
	retained := 0
	for i := len(b.undo) - 1; i >= 0; i-- {
		retained += len(b.undo[i].before) + len(b.undo[i].after)
		if retained > 16384 || len(b.undo)-i > maxHistory {
			b.undo = append([]Edit(nil), b.undo[i+1:]...)
			break
		}
	}
	return nil
}

func (b *Buffer) history(redo bool) error {
	if err := b.unchangedSource(); err != nil {
		return err
	}
	from, to := &b.undo, &b.redo
	if redo {
		from, to = to, from
	}
	if len(*from) == 0 {
		return errors.New("no operation available")
	}
	e := (*from)[len(*from)-1]
	*from = (*from)[:len(*from)-1]
	remove, patch, position := e.inserted, e.before, e.at
	if redo {
		remove, patch, position = e.removed, e.after, e.at+e.inserted
	}
	b.pieces = b.patched(e.at, remove, patch)
	b.index()
	b.cursor = position
	b.state = e.prior
	if redo {
		b.state = e.next
	}
	*to = append(*to, e)
	return nil
}

func (b *Buffer) search(needle string) (int64, error) {
	found := int64(-1)
	err := b.matches(needle, b.cursor, func(at int64) bool { found = at; return false })
	return found, err
}

// matches streams from start until visit returns false, retaining overlapping prefixes.
func (b *Buffer) matches(needle string, start int64, visit func(int64) bool) error {
	if err := b.unchangedSource(); err != nil {
		return err
	}
	if needle == "" || len(needle) > 4096 || !utf8.ValidString(needle) {
		return errors.New("search requires 1–4096 bytes of UTF-8")
	}
	prefix := make([]int, len(needle))
	for i, j := 1, 0; i < len(needle); i++ {
		for j > 0 && needle[i] != needle[j] {
			j = prefix[j-1]
		}
		if needle[i] == needle[j] {
			j++
		}
		prefix[i] = j
	}
	data := make([]byte, b.memory)
	matched := 0
	for at := start; at < b.size; {
		n, err := b.read(data[:min(int64(len(data)), b.size-at)], at)
		if err != nil {
			return err
		}
		for i, ch := range data[:n] {
			for matched > 0 && ch != needle[matched] {
				matched = prefix[matched-1]
			}
			if ch == needle[matched] {
				matched++
			}
			if matched == len(needle) {
				if !visit(at + int64(i+1-len(needle))) {
					return nil
				}
				matched = prefix[matched-1]
			}
		}
		at += int64(n)
	}
	return nil
}

func (b *Buffer) viewport(length int) ([]byte, error) {
	if err := b.unchangedSource(); err != nil {
		return nil, err
	}
	data := make([]byte, min(int64(length), b.size-b.cursor))
	_, err := b.read(data, b.cursor)
	return data, err
}

type FileVersion struct {
	Device, Inode  uint64
	Size, Modified int64
	Mode           uint32
}

func fileVersion(info fs.FileInfo) FileVersion {
	st := info.Sys().(*syscall.Stat_t)
	return FileVersion{uint64(st.Dev), uint64(st.Ino), info.Size(), info.ModTime().UnixNano(), uint32(info.Mode().Perm())}
}
func openFile(root *os.Root, name string) (*os.File, FileVersion, error) {
	initial, err := root.Lstat(name)
	if err != nil {
		return nil, FileVersion{}, err
	}
	if !initial.Mode().IsRegular() || initial.Mode()&(fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky) != 0 {
		return nil, FileVersion{}, fmt.Errorf("%q must be an ordinary regular file", name)
	}
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, FileVersion{}, err
	}
	actual, err := file.Stat()
	if err != nil || !actual.Mode().IsRegular() || !os.SameFile(initial, actual) {
		file.Close()
		return nil, FileVersion{}, errors.New("file changed while opening")
	}
	return file, fileVersion(actual), nil
}
