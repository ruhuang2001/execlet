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
}
