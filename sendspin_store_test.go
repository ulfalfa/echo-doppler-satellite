package main

import (
	"bytes"
	"path/filepath"
	"testing"
)

func TestPairingTokenMatchesTheSpecificationVector(t *testing.T) {
	key, psk := make([]byte, 32), make([]byte, 32)
	for i := range key {
		key[i], psk[i] = byte(i), byte(0xe0+i)
	}
	const want = "SP:0AAAQEAYEAUDAOCAJBIFQYDIOB4IBCEQTCQKRMFYYDENBWHA5DYP6BYPC4PSOLZXH5DU6V97M5XXO74HR6LZ7J5PW674PT6X37T6757Y"
	if got := pairingToken(key, psk); got != want {
		t.Errorf("token = %s\nwant    %s", got, want)
	}
	for _, in := range []string{want, "  " + want + "\n", want[3:], "sp:0" + want[4:]} {
		gotKey, gotPSK, err := parsePairingToken(in)
		if err != nil || !bytes.Equal(gotKey, key) || !bytes.Equal(gotPSK, psk) {
			t.Errorf("parse(%q) = %x %x, %v", in, gotKey, gotPSK, err)
		}
	}
	for _, bad := range []string{"", "SP:", "SP:1AAAA", "SP:0AAAA", "SP:0!!!"} {
		if _, _, err := parsePairingToken(bad); err == nil {
			t.Errorf("parse(%q) must fail", bad)
		}
	}
}

func TestStoreKeepsTheSamePairingPSK(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sendspin.json")
	first, err := openSendspinStore(path)
	if err != nil {
		t.Fatal(err)
	}
	second, err := openSendspinStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.PairingPSK()) != 32 || !bytes.Equal(first.PairingPSK(), second.PairingPSK()) {
		t.Error("the pairing PSK must be made once and kept")
	}
}

func TestStoreMatchesByCategoryAndID(t *testing.T) {
	st, err := openSendspinStore(filepath.Join(t.TempDir(), "s.json"))
	if err != nil {
		t.Fatal(err)
	}
	lt := bytes.Repeat([]byte{7}, 32)
	if err := st.AddRecord("server-a", lt); err != nil {
		t.Fatal(err)
	}
	if p, _, ok := st.Match(pskCategoryPairing, pskID(st.PairingPSK())); !ok || !bytes.Equal(p, st.PairingPSK()) {
		t.Error("the pairing PSK must be found by its id")
	}
	if p, server, ok := st.Match(pskCategoryLongTerm, pskID(lt)); !ok || server != "server-a" || !bytes.Equal(p, lt) {
		t.Errorf("long-term lookup = %x %q %v", p, server, ok)
	}
	// a key under a different category is a miss
	if _, _, ok := st.Match(pskCategoryPairing, pskID(lt)); ok {
		t.Error("a long-term id must not match as a pairing PSK")
	}
	if _, _, ok := st.Match(pskCategoryLongTerm, pskID(st.PairingPSK())); ok {
		t.Error("the pairing id must not match as a long-term PSK")
	}
	if _, _, ok := st.Match(pskCategoryLongTerm, "nope"); ok {
		t.Error("an unknown id must miss")
	}
}

func TestRecordsAreReplacedLimitedAndRemoved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.json")
	st, err := openSendspinStore(path)
	if err != nil {
		t.Fatal(err)
	}
	old, fresh := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
	if err := st.AddRecord("a", old); err != nil {
		t.Fatal(err)
	}
	if err := st.AddRecord("a", fresh); err != nil { // paired again
		t.Fatal(err)
	}
	if st.RecordCount() != 1 {
		t.Fatalf("records = %d, want the old one replaced", st.RecordCount())
	}
	if _, _, ok := st.Match(pskCategoryLongTerm, pskID(old)); ok {
		t.Error("the replaced PSK must be gone")
	}
	for i := 0; i < maxPairingRecords+3; i++ {
		if err := st.AddRecord(string(rune('b'+i)), bytes.Repeat([]byte{byte(10 + i)}, 32)); err != nil {
			t.Fatal(err)
		}
	}
	if st.RecordCount() != maxPairingRecords {
		t.Errorf("records = %d, want at most %d", st.RecordCount(), maxPairingRecords)
	}
	last := bytes.Repeat([]byte{byte(10 + maxPairingRecords + 2)}, 32)
	if _, _, ok := st.Match(pskCategoryLongTerm, pskID(last)); !ok {
		t.Error("the newest record must survive the eviction")
	}
	if err := st.RemoveRecord(last); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := st.Match(pskCategoryLongTerm, pskID(last)); ok {
		t.Error("a removed record must be gone")
	}
	reopened, err := openSendspinStore(path)
	if err != nil || reopened.RecordCount() != maxPairingRecords-1 {
		t.Errorf("reopened: %d records, err %v", reopened.RecordCount(), err)
	}
}

func TestBrokenStoreIsAnErrorAndNotReplaced(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.json")
	if err := writeFileAtomic(path, []byte(`{"pairing_psk":"short"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := openSendspinStore(path); err == nil {
		t.Error("a store without a valid pairing PSK must be reported")
	}
}
