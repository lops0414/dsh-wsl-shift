package proto

import (
	"bytes"
	"testing"
)

func TestStatKV(t *testing.T) {
	want := Stat{
		Mode:    0o100644,
		Size:    12345,
		MtimeNs: 1700000000000000000,
		AtimeNs: 1700000000000000001,
		CtimeNs: 1700000000000000002,
		Ino:     0xdeadbeef,
		IsDir:   false,
		IsLink:  true,
	}
	got, err := DecodeStat(mustKV(t, EncodeStatKV(want)))
	if err != nil {
		t.Fatalf("DecodeStat: %v", err)
	}
	if got != want {
		t.Fatalf("stat mismatch:\n got %+v\nwant %+v", got, want)
	}
}

func TestErrorKV(t *testing.T) {
	kv := mustKV(t, EncodeErrorKV(NewError(ErrnoNoEnt, "no such file: /x\ny")))
	err := kv.ErrnoOf()
	if err == nil {
		t.Fatal("want error")
	}
	e, ok := err.(*Error)
	if !ok {
		t.Fatalf("want *Error, got %T", err)
	}
	if e.Errno != ErrnoNoEnt {
		t.Fatalf("errno = %d", e.Errno)
	}
	if bytes.ContainsAny([]byte(kv["msg"]), "\n") {
		t.Fatalf("message must not contain newline: %q", kv["msg"])
	}
}

func TestOkKV(t *testing.T) {
	kv := mustKV(t, EncodeKV("ok", 1, "handle", "abc"))
	if err := kv.ErrnoOf(); err != nil {
		t.Fatalf("ErrnoOf: %v", err)
	}
	if kv["handle"] != "abc" {
		t.Fatalf("handle = %q", kv["handle"])
	}
}

func TestEntriesRoundTrip(t *testing.T) {
	want := []DirEntry{
		{Name: "a.txt", Mode: 0o100644, Size: 3, MtimeNs: 111, Ino: 7},
		{Name: "子目录", Mode: 0o040755, Size: 0, MtimeNs: 222, Ino: 8},
		{Name: "with space and = sign", Mode: 0o100755, Size: 9, MtimeNs: 333, Ino: 9},
	}
	got, err := DecodeEntries(EncodeEntriesKV(want))
	if err != nil {
		t.Fatalf("DecodeEntries: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("len = %d want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("entry %d: got %+v want %+v", i, got[i], want[i])
		}
	}
}

func TestDecodeEntriesRejectsGarbage(t *testing.T) {
	if _, err := DecodeEntries([]byte("hello=1\n")); err == nil {
		t.Fatal("want error for non-entry line")
	}
	if _, err := DecodeEntries([]byte("d\t9\t33188\t1\t1\t1\tab\n")); err == nil {
		t.Fatal("want error for mismatched name length")
	}
}

func TestParseKVRejectsMalformed(t *testing.T) {
	if _, err := ParseKV([]byte("novalue\n")); err == nil {
		t.Fatal("want error")
	}
}

func mustKV(t *testing.T, data []byte) KV {
	t.Helper()
	kv, err := ParseKV(data)
	if err != nil {
		t.Fatalf("ParseKV: %v", err)
	}
	return kv
}
