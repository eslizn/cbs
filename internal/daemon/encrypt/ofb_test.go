package encrypt

import (
	"encoding/hex"
	"testing"
)

func TestTransformIsSymmetric(t *testing.T) {
	key := []byte("0123456789abcdef")
	data := make([]byte, 1024)
	for i := range data {
		data[i] = byte(i)
	}
	want := append([]byte(nil), data...)
	if err := Transform(key, 4096, data); err != nil {
		t.Fatal(err)
	}
	if string(data) == string(want) {
		t.Fatal("transform did not change data")
	}
	if err := Transform(key, 4096, data); err != nil {
		t.Fatal(err)
	}
	if string(data) != string(want) {
		t.Fatal("decrypt did not restore data")
	}
}

func TestTransformMatchesOfficialAESOFBVector(t *testing.T) {
	key := []byte("0123456789abcdef")
	data := make([]byte, 32)
	for i := range data {
		data[i] = byte(i)
	}
	if err := Transform(key, 0, data); err != nil {
		t.Fatal(err)
	}
	want, err := hex.DecodeString("58e64edd053752aded94331c8c17ed83a8422d913d5631107a6c07cd05eed404")
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != string(want) {
		t.Fatalf("official vector mismatch: got %x want %x", data, want)
	}
}
