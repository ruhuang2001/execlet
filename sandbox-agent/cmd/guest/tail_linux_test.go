package main

import (
	"bytes"
	"testing"

	"github.com/ruhuang2001/execlet/internal/guestprotocol"
)

func TestFragmentedPrefixReads(t *testing.T) {
	buf := &jobTail{keepPrefix: true}
	w := tailWriter{tail: buf}
	want := bytes.Repeat([]byte("ab"), 4096)
	for i := range want {
		if _, err := w.Write(want[i : i+1]); err != nil {
			t.Fatal(err)
		}
	}
	var got protocol.Result
	buf.read(protocol.Request{Offset: 5}, &got)
	if !bytes.Equal(got.Stdout, want[5:]) || got.Next != int64(len(want)) {
		t.Fatalf("read %d bytes after cursor 5, next %d", len(got.Stdout), got.Next)
	}

	stderr := tailWriter{tail: buf, stderr: true}
	_, _ = stderr.Write(bytes.Repeat([]byte("x"), 1<<20))
	buf.changed = make(chan struct{}, 1)
	_, _ = w.Write([]byte("lost"))
	select {
	case <-buf.changed:
	default:
		t.Fatal("dropped output did not wake the reader")
	}
	last := int64(1<<20 - len(want))
	var page, end protocol.Result
	buf.read(protocol.Request{Offset: got.Next, ErrOffset: last - 3}, &page)
	if string(page.Stderr) != "xxx" || page.ErrNext != last || len(page.Stdout) != 0 {
		t.Fatal("the retained prefix changed after overflow")
	}
	buf.read(protocol.Request{Offset: page.Next, ErrOffset: page.ErrNext}, &end)
	if end.Next != got.Next+4 || end.ErrNext != 1<<20 || len(end.Stdout)+len(end.Stderr) != 0 {
		t.Fatalf("wrong truncation cursors: stdout %d, stderr %d", end.Next, end.ErrNext)
	}

	interleaved := &jobTail{keepPrefix: true}
	stdout := tailWriter{tail: interleaved}
	stderr = tailWriter{tail: interleaved, stderr: true}
	wantOut := bytes.Repeat([]byte("o"), 4097)
	wantErr := bytes.Repeat([]byte("e"), 4097)
	for i := range wantOut {
		if _, err := stdout.Write(wantOut[i : i+1]); err != nil {
			t.Fatal(err)
		}
		if _, err := stderr.Write(wantErr[i : i+1]); err != nil {
			t.Fatal(err)
		}
	}
	var outPage, errPage protocol.Result
	interleaved.read(protocol.Request{}, &outPage)
	interleaved.read(protocol.Request{Offset: outPage.Next}, &errPage)
	if !bytes.Equal(outPage.Stdout, wantOut) || outPage.Next != int64(len(wantOut)) ||
		!bytes.Equal(errPage.Stderr, wantErr) || errPage.ErrNext != int64(len(wantErr)) {
		t.Fatalf("fragmented interleaved output was truncated: stdout %d/%d, stderr %d/%d",
			len(outPage.Stdout), len(wantOut), len(errPage.Stderr), len(wantErr))
	}
}
