package protocol

import (
	"bytes"
	"encoding/hex"
	"testing"
)

func TestHelloWireRoundTrip(t *testing.T) {
	want, err := hex.DecodeString("000000010000001000000002630000000002640000000000")
	if err != nil {
		t.Fatal(err)
	}
	got, err := Marshal(Message{Type: Hello, Body: HelloBody{Container: "c", Database: "d"}})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("wire mismatch:\n got %x\nwant %x", got, want)
	}
	msg, err := ReadMessage(bytes.NewReader(got))
	if err != nil {
		t.Fatal(err)
	}
	if msg.Type != Hello || msg.Body != (HelloBody{Container: "c", Database: "d"}) {
		t.Fatalf("round trip = %#v, want HELLO", msg)
	}
}

func TestReadWireRoundTrip(t *testing.T) {
	original := Message{Type: Read, Body: ReadBody{Block: 7, MRU: []uint32{3, 1}, Auth: "token"}}
	data, err := Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := ReadMessage(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	got := decoded.Body.(ReadBody)
	if got.Block != 7 || got.Auth != "token" || len(got.MRU) != 2 || got.MRU[0] != 3 || got.MRU[1] != 1 {
		t.Fatalf("decoded READ = %#v", got)
	}
}

func TestRejectsMalformedFrame(t *testing.T) {
	_, err := ReadMessage(bytes.NewReader([]byte{0, 0, 0, byte(Hello), 0, 0, 0, 8, 0}))
	if err == nil {
		t.Fatal("truncated frame accepted")
	}
}
