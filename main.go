package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
)

const version = "0.1.0"

const usage = `Pageweir edits regular UTF-8 files in a bounded terminal session.

Usage
  pageweir [--buffer-kib 16..1024] FILE
  pageweir recover [--copy NEW_FILE] [--buffer-kib 16..1024] FILE
  pageweir version

Run help during a session for editing commands. Use -- before a filename that begins with a dash.
`

const commands = `View        view [BYTES], status
Navigate    seek BYTE, start, end, left [COUNT], right [COUNT], next-line, find "TEXT", count "TEXT"
Edit        insert "TEXT", delete BYTES, undo, redo
File        save, quit, quit!
Quoted text accepts escapes such as \n and \t. Positions and deletion lengths use bytes.
`

type session struct {
	buffer  *Buffer
	out     io.Writer
	elapsed time.Duration
	last    string
	findAt  int64
	needle  string
}

func displayError(out io.Writer, err error) {
	fmt.Fprintln(out, strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return '�'
	}, err.Error()))
}

func (s *session) status() {
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	var rusage syscall.Rusage
	peak := "unavailable"
	if syscall.Getrusage(syscall.RUSAGE_SELF, &rusage) == nil {
		rss := rusage.Maxrss
		if runtime.GOOS == "linux" {
			rss *= 1024
		}
		peak = fmt.Sprintf("%d B", rss)
	}
	fmt.Fprintf(s.out, "Cursor %d / %d B · %d pieces · unsaved %t\n", s.buffer.cursor, s.buffer.size, len(s.buffer.pieces), s.buffer.dirty())
	fmt.Fprintf(s.out, "I/O buffer %d KiB · Go heap %d B · peak RSS %s\n", s.buffer.memory/1024, memory.HeapAlloc, peak)
	if s.last != "" {
		fmt.Fprintf(s.out, "Previous action %s · %.3f ms\n", s.last, float64(s.elapsed)/float64(time.Millisecond))
	}
}

func count(arg string, fallback, low, high int64) (int64, error) {
	if arg == "" && fallback >= 0 {
		return fallback, nil
	}
	n, err := strconv.ParseInt(arg, 10, 64)
	if err != nil || n < low || n > high {
		return 0, fmt.Errorf("enter a whole number from %d through %d", low, high)
	}
	return n, nil
}

func quoted(arg string) (string, error) {
	if len(arg) < 2 || arg[0] != '"' {
		return "", fmt.Errorf("use double quotes around text")
	}
	value, err := strconv.Unquote(arg)
	if err != nil {
		return "", fmt.Errorf("invalid quoted text")
	}
	return value, nil
}

func (s *session) execute(command, arg string) (bool, error) {
	switch command {
	case "help", "status", "start", "end", "next-line", "undo", "redo", "save", "quit", "quit!":
		if arg != "" {
			return false, fmt.Errorf("%s accepts no arguments", command)
		}
	case "":
		return false, nil
	}
	b := s.buffer
	switch command {
	case "help":
		fmt.Fprint(s.out, commands)
	case "status":
		s.status()
	case "view":
		n, err := count(arg, 240, 1, 4096)
		if err != nil {
			return false, err
		}
		data, err := b.viewport(int(n))
		if err != nil {
			return false, err
		}
		fmt.Fprintf(s.out, "%d  %s\n", b.cursor, strconv.QuoteToGraphic(string(data)))
	case "start":
		return false, b.seek(0)
	case "end":
		return false, b.seek(b.size)
	case "seek":
		n, err := count(arg, -1, 0, b.size)
		if err != nil {
			return false, err
		}
		return false, b.seek(n)
	case "left", "right":
		n, err := count(arg, 1, 1, 4096)
		if err != nil {
			return false, err
		}
		if command == "left" {
			n = -n
		}
		return false, b.motion(int(n))
	case "next-line":
		at, err := b.search("\n")
		if err != nil {
			return false, err
		}
		if at < 0 {
			return false, fmt.Errorf("no next line")
		}
		return false, b.seek(at + 1)
	case "count":
		value, err := quoted(arg)
		if err != nil {
			return false, err
		}
		var total int64
		if err := b.matches(value, 0, func(int64) bool { total++; return true }); err != nil {
			return false, err
		}
		_, err = fmt.Fprintf(s.out, "Matches: %d\n", total)
		return false, err
	case "find":
		value, err := quoted(arg)
		if err != nil {
			return false, err
		}
		start := b.cursor
		if s.needle == value && s.findAt == b.cursor {
			if err := b.motion(1); err != nil {
				return false, err
			}
		}
		at, err := b.search(value)
		b.cursor = start
		if err != nil {
			return false, err
		}
		if at < 0 {
			return false, fmt.Errorf("text not found after byte %d", start)
		}
		if err := b.seek(at); err != nil {
			return false, err
		}
		s.findAt, s.needle = at, value
		fmt.Fprintf(s.out, "Match at byte %d\n", at)
	case "insert":
		value, err := quoted(arg)
		if err != nil {
			return false, err
		}
		return false, b.edit(0, value)
	case "delete":
		n, err := count(arg, -1, 1, b.size-b.cursor)
		if err != nil {
			return false, err
		}
		return false, b.edit(n, "")
	case "undo", "redo":
		return false, b.history(command == "redo")
	case "save":
		if b.dirty() {
			if err := b.save(); err != nil {
				return false, err
			}
			fmt.Fprintf(s.out, "Saved %d bytes\n", b.size)
		} else {
			fmt.Fprintln(s.out, "No unsaved edits")
		}
	case "quit":
		if b.dirty() {
			return false, fmt.Errorf("unsaved edits; use save or quit!")
		}
		return true, nil
	case "quit!":
		return true, nil
	default:
		return false, fmt.Errorf("unknown command; run help")
	}
	return false, nil
}

func (s *session) loop(in io.Reader, errOut io.Writer, interactive bool) int {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 4096), 272*1024)
	failed := false
	for {
		if interactive {
			fmt.Fprintf(s.out, "%d › ", s.buffer.cursor)
		}
		if !scanner.Scan() {
			break
		}
		line := strings.TrimSpace(scanner.Text())
		command, arg, _ := strings.Cut(line, " ")
		started := time.Now()
		if command != "" && command != "find" && command != "count" && command != "view" && command != "status" && command != "help" {
			s.needle = ""
		}
		done, err := s.execute(command, strings.TrimSpace(arg))
		if command != "" && command != "status" {
			s.last, s.elapsed = command, time.Since(started)
		}
		if err != nil {
			displayError(errOut, err)
			failed = true
		}
		if done {
			if failed && !interactive {
				return 1
			}
			return 0
		}
	}
	if err := scanner.Err(); err != nil {
		displayError(errOut, err)
		failed = true
	}
	if s.buffer.dirty() {
		fmt.Fprintln(errOut, "Input ended with edits that were not confirmed saved.")
		return 1
	}
	if failed {
		return 1
	}
	return 0
}

func run(args []string, in io.Reader, out, errOut io.Writer, interactive bool) int {
	if len(args) == 1 && args[0] == "version" {
		fmt.Fprintln(out, "pageweir", version)
		return 0
	}
	recovering := len(args) > 0 && args[0] == "recover"
	if recovering {
		args = args[1:]
	}
	flags := flag.NewFlagSet("pageweir", flag.ContinueOnError)
	flags.SetOutput(errOut)
	flags.Usage = func() { fmt.Fprint(errOut, usage) }
	budget := flags.Int("buffer-kib", 64, "maximum size of a streaming I/O buffer in KiB")
	copyPath := ""
	if recovering {
		flags.StringVar(&copyPath, "copy", "", "write verified staged bytes to an unused destination")
	}
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if flags.NArg() != 1 || *budget < 16 || *budget > 1024 {
		fmt.Fprint(errOut, usage)
		return 2
	}
	path := flags.Arg(0)
	fail := func(err error) int {
		displayError(errOut, err)
		return 1
	}
	if recovering {
		if err := recoverSave(path, copyPath, *budget*1024); err != nil {
			return fail(err)
		}
		fmt.Fprintln(out, "Verified staged bytes recovered")
		return 0
	}
	started := time.Now()
	b, err := openBuffer(path, *budget*1024)
	if err != nil {
		return fail(err)
	}
	defer b.close()
	s := &session{buffer: b, out: out, elapsed: time.Since(started), last: "open", findAt: -1}
	if interactive {
		fmt.Fprintf(out, "Pageweir  %s  ·  %d bytes\nRun help for commands.\n", strconv.QuoteToGraphic(b.name), b.size)
	}
	return s.loop(in, errOut, interactive)
}

func main() {
	info, err := os.Stdin.Stat()
	interactive := err == nil && info.Mode()&os.ModeCharDevice != 0
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr, interactive))
}
