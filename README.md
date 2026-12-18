# Pageweir

Pageweir is a terminal editor for opening and modifying large UTF-8 files. It reads small windows on demand and keeps the original file open for positioned reads, so opening a file does not copy its contents into the Go heap.

## Install

Use the matching executable archive from [GitHub Releases](https://github.com/orivstelq/pageweir/releases), or build the source with Go 1.27.5 or later. The release targets are Apple Silicon macOS and x86-64 Linux.

```sh
go build -trimpath -buildvcs=false -o pageweir .
./pageweir --buffer-kib 64 path/to/file.txt
```

## Edit a file

Copy the example before trying a save.

```sh
cp examples/station.txt /tmp/pageweir-station.txt
printf '%s\n' 'find "West"' 'view 25' 'end' 'insert "06:55  East platform  arrival\n"' 'undo' 'redo' 'save' 'quit' |
  ./pageweir --buffer-kib 16 /tmp/pageweir-station.txt
```

An interactive session displays the current byte position at its prompt. Use `help` for the full command list.

| Command | Effect |
| --- | --- |
| `view [BYTES]` | Display a window starting at the cursor with visible escapes for line breaks and control characters. |
| `seek BYTE`, `start`, `end` | Jump to a UTF-8 boundary. |
| `left [COUNT]`, `right [COUNT]`, `next-line` | Move by Unicode scalar values or to the next LF-delimited line. |
| `find "TEXT"` | Search forward for exact text. Repeat to move to the next occurrence. |
| `count "TEXT"` | Count exact matches across the entire edited buffer, including overlaps. The cursor and repeat-find position stay in place. |
| `insert "TEXT"`, `delete BYTES` | Edit at the cursor. Quoted strings accept escape sequences such as `\n`. |
| `undo`, `redo` | Move through the bounded edit history. |
| `status` | Inspect cursor, size, streaming buffer, Go heap, peak process RSS and previous command latency. |
| `save`, `quit`, `quit!` | Save explicitly, exit when clean, or discard unsaved edits. |

## Recover a prepared save

Before replacement, save writes and syncs a same-directory stage plus a receipt containing its length and SHA-256. If interrupted after preparation, run:

```sh
./pageweir recover path/to/file.txt
./pageweir recover --copy path/to/new-file.txt path/to/file.txt
```

Use the second form to recover the verified content under an unused name, including when the target has changed. The prepared stage remains available after copying. An interruption before the receipt is installed can leave a private `.pageweir-*.stage` in the file's directory. Leave the original in place. After checking that the editor and recovery have exited and that no receipt refers to the stage, the file owner can remove the orphan.

## Formats and limits

Pageweir accepts ordinary regular files up to 2 GiB. UTF-8 movement follows scalar values and rejects a move through invalid sequences. It preserves original bytes that were left alone, including CRLF, LF, BOM and malformed sequences. The editor displays CR and LF as escapes. The next-line command scans for LF and inserted newlines are explicit. It preserves Unix permission bits on replacement. Atomic replacement gives the file a new inode. ACLs, ownership metadata, extended attributes and other hard links stay with the original inode. Use an ordinary user-owned copy if those details matter.

The 16–1,024 KiB option caps a streaming read or save buffer. Metadata, Go runtime allocations, command parsing and process RSS are measured separately. A session retains up to 8,192 pieces, 128 undo operations or 16,384 history references, and 64 MiB of inserted text. Saving requires room for a complete staged replacement. Reopen a saved file to release older edit data. Use files in a trusted local directory. Pageweir serializes its own saves and checks for external changes before replacement. Coordinate separately with other tools that can write or rename the same file.

## Verify

```sh
GOMAXPROCS=2 go test -p 2 -count=1 -v ./...
go vet -p 2 ./...
```

The tests compare edits with a string model, check searches across pieces and read windows, rehearse interrupted and failed saves, and edit near the end of a generated file larger than the configured buffer. [Design and research](docs/design.md) · [Security](SECURITY.md) · [Release notes](CHANGELOG.md)

On Apple Silicon, the 34,603,008-byte test file used a 16 KiB streaming buffer. After adding four bytes at the end and saving, the process reported about 1.14 MiB of Go heap and 8.08 MiB peak RSS. The save took about 82 ms on that run. The test prints fresh measurements from the host each time.
