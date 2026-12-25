package main

import (
	"bytes"
	"testing"
)

func TestPBRoundTrip(t *testing.T) {
	var w pbWriter
	w.uvarint(1, 300)
	w.boolean(2, true)
	w.str(3, "jarvis")
	w.float32(4, 1.5)
	w.bytes(5, []byte{0, 1, 2, 255})

	m, err := parseMessage(w.buf)
	if err != nil {
		t.Fatalf("parseMessage: %v", err)
	}
	if got := m.uvarint(1); got != 300 {
		t.Errorf("uvarint = %d, want 300", got)
	}
	if !m.boolean(2) {
		t.Error("boolean = false, want true")
	}
	if got := m.str(3); got != "jarvis" {
		t.Errorf("str = %q, want jarvis", got)
	}
	if got := m.float32(4); got != 1.5 {
		t.Errorf("float32 = %v, want 1.5", got)
	}
	if got := m[5].b; !bytes.Equal(got, []byte{0, 1, 2, 255}) {
		t.Errorf("bytes = %v", got)
	}
}

func TestPBOmitsDefaults(t *testing.T) {
	var w pbWriter
	w.uvarint(1, 0)
	w.boolean(2, false)
	w.str(3, "")
	w.float32(4, 0)
	if len(w.buf) != 0 {
		t.Errorf("default values were encoded: % x", w.buf)
	}
}

// Known encoding from the protobuf documentation: field 1 = 150 is 08 96 01.
func TestPBKnownVector(t *testing.T) {
	var w pbWriter
	w.uvarint(1, 150)
	if !bytes.Equal(w.buf, []byte{0x08, 0x96, 0x01}) {
		t.Errorf("got % x, want 08 96 01", w.buf)
	}
}

func TestPBTruncated(t *testing.T) {
	cases := map[string][]byte{
		"varint without value": {0x08},
		"length past end":      {0x1a, 0x05, 'a'},
		"fixed32 short":        {0x25, 0x00},
	}
	for name, data := range cases {
		if _, err := parseFields(data); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestPBNestedMessage(t *testing.T) {
	var inner pbWriter
	inner.float32(3, 2)
	var outer pbWriter
	outer.message(4, &inner)

	m, err := parseMessage(outer.buf)
	if err != nil {
		t.Fatal(err)
	}
	in, err := parseMessage(m[4].b)
	if err != nil {
		t.Fatal(err)
	}
	if got := in.float32(3); got != 2 {
		t.Errorf("nested float = %v, want 2", got)
	}
}
