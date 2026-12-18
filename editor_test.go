package main

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const testBudget = 16 << 10

func freshFile(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "document.txt")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func editor(t *testing.T, path string) *Buffer {
	t.Helper()
	b, err := openBuffer(path, testBudget)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.close() })
	return b
}

func requireText(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Fatalf("read %s: got %q, err %v, want %q", filepath.Base(path), got, err, want)
	}
}

func bufferText(t *testing.T, b *Buffer, want string) {
	t.Helper()
	all := make([]byte, b.size)
	n, err := b.read(all, 0)
	if err != nil || n != len(want) || string(all) != want {
		t.Fatalf("pieces differ: got %q, err %v, want %q", all, err, want)
	}
}

func TestPieceOperationsAgainstString(t *testing.T) {
	const base = "Île\r\n雲 – 小舟 🛶\n"
	b := editor(t, freshFile(t, base))
	states := []string{base}
	rng := rand.New(rand.NewPCG(37, 8))
	for i := 0; i < 120; i++ {
		original := states[len(states)-1]
		ends := slices.Collect(func(yield func(int) bool) {
			for at := range original {
				if !yield(at) {
					return
				}
			}
			yield(len(original))
		})
		first := rng.IntN(len(ends))
		last := first + rng.IntN(len(ends)-first)
		start, end := ends[first], ends[last]
		value := []string{"x", "Éλ", "🍂", "\n", ""}[rng.IntN(5)]
		if end == start && value == "" {
			value = "z"
		}
		if err := b.seek(int64(start)); err != nil {
			t.Fatal(i, err)
		}
		if err := b.edit(int64(end-start), value); err != nil {
			t.Fatal(i, err)
		}
		want := original[:start] + value + original[end:]
		states = append(states, want)
		bufferText(t, b, want)
	}
	for i := len(states) - 2; i >= 0; i-- {
		if err := b.history(false); err != nil {
			t.Fatal(i, err)
		}
		bufferText(t, b, states[i])
	}
	for i := 1; i < len(states); i++ {
		if err := b.history(true); err != nil {
			t.Fatal(i, err)
		}
		bufferText(t, b, states[i])
	}
}

func TestUnicodeSearchAcrossPieceAndWindow(t *testing.T) {
	prefix := strings.Repeat("a", testBudget-2)
	b := editor(t, freshFile(t, prefix+"é🍂\r\n"))
	if err := b.seek(testBudget - 1); err == nil {
		t.Fatal("seek split a UTF-8 sequence")
	}
	if err := b.seek(testBudget - 2); err != nil {
		t.Fatal(err)
	}
	if err := b.edit(1, ""); err == nil {
		t.Fatal("delete split a UTF-8 sequence")
	}
	if err := b.motion(1); err != nil || b.cursor != testBudget {
		t.Fatalf("motion: cursor %d err %v", b.cursor, err)
	}
	if err := b.edit(0, "海"); err != nil {
		t.Fatal(err)
	}
	if err := b.motion(-1); err != nil || b.cursor != testBudget {
		t.Fatalf("backward: cursor %d err %v", b.cursor, err)
	}
	if err := b.seek(0); err != nil {
		t.Fatal(err)
	}
	at, err := b.search("é海🍂")
	if err != nil || at != testBudget-2 {
		t.Fatalf("cross-boundary search: %d %v", at, err)
	}
}

func TestRecoveryChecksAndPreservesOriginal(t *testing.T) {
	const original = "north\r\nsouth\n"
	const changed = "west\nnorth\r\nsouth\n"
	t.Run("interrupted then resumed", func(t *testing.T) {
		path := freshFile(t, original)
		if err := os.Chmod(path, 0o400); err != nil {
			t.Fatal(err)
		}
		b := editor(t, path)
		if err := b.edit(0, "west\n"); err != nil {
			t.Fatal(err)
		}
		if _, err := b.prepare(); err != nil {
			t.Fatal(err)
		}
		requireText(t, path, original)
		if err := recoverSave(path, "", testBudget); err != nil {
			t.Fatal(err)
		}
		requireText(t, path, changed)
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o400 {
			t.Fatalf("mode changed: %v, %v", info, err)
		}
		if _, err := b.root.Lstat(receiptName(b.name)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("receipt remains: %v", err)
		}
	})
	t.Run("target was replaced before rename", func(t *testing.T) {
		path := freshFile(t, original)
		b := editor(t, path)
		if err := b.edit(0, "west\n"); err != nil {
			t.Fatal(err)
		}
		if _, err := b.prepare(); err != nil {
			t.Fatal(err)
		}
		external := filepath.Join(filepath.Dir(path), "external")
		if err := os.WriteFile(external, []byte("external content"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(external, path); err != nil {
			t.Fatal(err)
		}
		if err := recoverSave(path, "", testBudget); err == nil {
			t.Fatal("recovered over external content")
		}
		requireText(t, path, "external content")
		copyPath := filepath.Join(filepath.Dir(path), "recovered")
		if err := recoverSave(path, copyPath, testBudget); err != nil {
			t.Fatal(err)
		}
		requireText(t, copyPath, changed)
		if err := recoverSave(path, copyPath, testBudget); !errors.Is(err, fs.ErrExist) {
			t.Fatalf("copy overwrote its destination: %v", err)
		}
	})
	t.Run("damaged stage", func(t *testing.T) {
		path := freshFile(t, original)
		b := editor(t, path)
		if err := b.edit(0, "west\n"); err != nil {
			t.Fatal(err)
		}
		record, err := b.prepare()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(filepath.Dir(path), record.Stage), []byte(strings.Repeat("x", len(changed))), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := recoverSave(path, "", testBudget); err == nil {
			t.Fatal("trusted a stage with an incorrect checksum")
		}
		copyPath := filepath.Join(filepath.Dir(path), "recovered")
		if err := recoverSave(path, copyPath, testBudget); err == nil {
			t.Fatal("copied a stage with an incorrect checksum")
		}
		if _, err := os.Lstat(copyPath); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("copy made unverified output visible: %v", err)
		}
		requireText(t, path, original)
	})
	t.Run("renamed before receipt cleanup", func(t *testing.T) {
		path := freshFile(t, original)
		b := editor(t, path)
		if err := b.edit(0, "west\n"); err != nil {
			t.Fatal(err)
		}
		record, err := b.prepare()
		if err != nil {
			t.Fatal(err)
		}
		if err := b.root.Rename(record.Stage, record.Target); err != nil {
			t.Fatal(err)
		}
		if err := recoverSave(path, "", testBudget); err != nil {
			t.Fatal(err)
		}
		requireText(t, path, changed)
	})
}

func TestCooperatingSessionsAndRepeatedSaves(t *testing.T) {
	path := freshFile(t, "base")
	b := editor(t, path)
	other := editor(t, path)
	held, err := lockDirectory(b.root)
	if err != nil {
		t.Fatal(err)
	}
	if err := other.save(); err == nil {
		held.Close()
		t.Fatal("a second session ignored the held lock")
	}
	held.Close()
	for _, insertion := range []string{"first ", "second "} {
		if err := b.edit(0, insertion); err != nil {
			t.Fatal(err)
		}
		if err := b.save(); err != nil {
			t.Fatal(err)
		}
	}
	requireText(t, path, "first second base")
	if err := other.edit(0, "stale "); err != nil {
		t.Fatal(err)
	}
	if err := other.save(); err == nil {
		t.Fatal("a stale editor overwrote the newer file")
	}
	requireText(t, path, "first second base")
}

func TestCLIEndToEnd(t *testing.T) {
	path := freshFile(t, "一灯\r\n")
	var out, problems bytes.Buffer
	input := `next-line
insert "sample\n"
undo
redo
save
start
find "灯"
right
view 32
status
quit
`
	if status := run([]string{"--buffer-kib", "16", path}, strings.NewReader(input), &out, &problems, false); status != 0 {
		t.Fatalf("status %d: %s", status, problems.String())
	}
	requireText(t, path, "一灯\r\nsample\n")
	for _, expected := range []string{`"\r\nsample\n"`, "Match at byte 3", "I/O buffer 16 KiB", "peak RSS", "Previous action view"} {
		if !strings.Contains(out.String(), expected) {
			t.Errorf("output missing %s:\n%s", expected, out.String())
		}
	}
	if status := run([]string{path}, strings.NewReader("insert \"unsaved\"\n"), &out, &problems, false); status == 0 {
		t.Fatal("unsaved pipe exited successfully")
	}
	requireText(t, path, "一灯\r\nsample\n")
}

func TestLargeFileUsesBoundedIO(t *testing.T) {
	path := freshFile(t, "")
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	block := []byte(strings.Repeat("data line\r\n", 4096))
	for i := 0; i < 768; i++ {
		if _, err := f.Write(block); err != nil {
			f.Close()
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	end := int64(len(block) * 768)
	var out, problems bytes.Buffer
	input := fmt.Sprintf("end\nstatus\nseek %d\nfind \"line\"\nend\ninsert \"尾\\n\"\nstatus\nsave\nstatus\nquit\n", end-64)
	if status := run([]string{"--buffer-kib", "16", path}, strings.NewReader(input), &out, &problems, false); status != 0 {
		t.Fatalf("status %d: %s", status, problems.String())
	}
	if !strings.Contains(out.String(), "I/O buffer 16 KiB") {
		t.Fatal(out.String())
	}
	t.Logf("controlled file %d bytes\n%s", end, out.String())
	changed, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer changed.Close()
	tail := make([]byte, len("data line\r\n尾\n"))
	if _, err := changed.ReadAt(tail, end-int64(len("data line\r\n"))); err != nil || string(tail) != "data line\r\n尾\n" {
		t.Fatalf("file tail %q, %v", tail, err)
	}
	info, err := changed.Stat()
	if err != nil || info.Size() != end+int64(len("尾\n")) {
		t.Fatalf("file size after save: %v %v", info, err)
	}
}

func TestCountMatchesAcrossWindowsAndEdits(t *testing.T) {
	b := editor(t, freshFile(t, strings.Repeat("x", testBudget-2)+"éé"))
	if err := b.seek(testBudget); err != nil {
		t.Fatal(err)
	}
	if err := b.edit(0, "é"); err != nil {
		t.Fatal(err)
	}
	pos := b.cursor
	var out bytes.Buffer
	s := session{buffer: b, out: &out}
	for _, tc := range []struct{ needle, want string }{{"éé", "Matches: 2\n"}, {"missing", "Matches: 0\n"}} {
		out.Reset()
		if _, err := s.execute("count", fmt.Sprintf("%q", tc.needle)); err != nil || out.String() != tc.want || b.cursor != pos {
			t.Fatalf("%v, %q at %d", err, out.String(), b.cursor)
		}
	}
	if _, err := s.execute("count", `""`); err == nil {
		t.Fatal("accepted empty search")
	}
}

func TestCountPreservesRepeatFind(t *testing.T) {
	var out, diag bytes.Buffer
	code := run([]string{freshFile(t, "aaaa")}, strings.NewReader("find \"aa\"\ncount \"aa\"\nfind \"aa\"\nquit\n"), &out, &diag, false)
	if code != 0 || !strings.Contains(out.String(), "Match at byte 0\nMatches: 3\nMatch at byte 1") {
		t.Fatalf("%d: %s %s", code, out.String(), diag.String())
	}
}
