package transport

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"testing"
)

func TestPackRespectsEscapedQuotes(t *testing.T) {
	rawBlob := bytes.Repeat([]byte{0x01, 0x02, 0x03, 0x04}, 300)
	b64 := base64.StdEncoding.EncodeToString(rawBlob)
	payload := map[string]string{
		"note": `escaped "quote" before blob \"end\"`,
		"data": b64,
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	packed := pack(encoded)
	if !bytes.Contains(packed, []byte{0xff}) {
		t.Fatal("expected pack to binary-encode the long base64 field after an escaped quote")
	}
	unpacked, err := unpack(packed)
	if err != nil {
		t.Fatalf("unpack failed: %v", err)
	}
	if !bytes.Equal(unpacked, encoded) {
		t.Fatal("round-trip mismatch after pack/unpack with escaped quotes")
	}

	// Ensure escaped quotes inside a non-base64 string do not misalign parsing.
	if got := nextUnescapedQuote([]byte(`abc\"def"ghi`), 0); got != 8 {
		t.Fatalf("nextUnescapedQuote = %d, want 8", got)
	}
	if got := nextUnescapedQuote([]byte(`abc\\`), 0); got != -1 {
		t.Fatalf("nextUnescapedQuote trailing escape = %d, want -1", got)
	}
}
