package tlv8

import (
	"bytes"
	"testing"
)

func TestFragmentReassembly(t *testing.T) {
	val := make([]byte, 300)
	for i := range val {
		val[i] = byte(i)
	}
	enc := Encode(Item{Tag: TagEncryptedData, Value: val})
	// A 300-byte value must split into a 255-byte and a 45-byte fragment.
	if len(enc) != 2+255+2+45 {
		t.Fatalf("unexpected encoded length %d", len(enc))
	}
	items, err := Decode(enc)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 reassembled item, got %d", len(items))
	}
	if items[0].Tag != TagEncryptedData || !bytes.Equal(items[0].Value, val) {
		t.Fatalf("reassembled value mismatch")
	}
	// Re-encode must be byte-identical.
	if got := Encode(items...); !bytes.Equal(got, enc) {
		t.Fatalf("re-encode mismatch")
	}
	// Consecutive short same-tag fragments also merge.
	short, err := Decode([]byte{TagPublicKey, 2, 0xaa, 0xbb, TagPublicKey, 1, 0xcc})
	if err != nil {
		t.Fatal(err)
	}
	if len(short) != 1 || !bytes.Equal(short[0].Value, []byte{0xaa, 0xbb, 0xcc}) {
		t.Fatalf("short merged fragments = %+v", short)
	}
}

func TestDecodeRejectsInvalidInput(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{"nil", nil},
		{"empty", []byte{}},
		{"truncated header", []byte{TagState}},
		{"truncated value", []byte{TagState, 4, 1, 2}},
	} {
		if _, err := Decode(tc.raw); err == nil {
			t.Errorf("%s: expected error", tc.name)
		}
	}
}

func TestAccessors(t *testing.T) {
	items := []Item{
		{Tag: TagIdentifier, Value: []byte("abc")},
		{Tag: TagState, Value: []byte{0x03}},
	}
	if got := GetString(items, TagIdentifier); got != "abc" {
		t.Fatalf("GetString = %q", got)
	}
	if got := GetString(items, TagProof); got != "" {
		t.Fatalf("GetString absent = %q", got)
	}
	if v, ok := GetUint8(items, TagState); !ok || v != 3 {
		t.Fatalf("GetUint8 = %d,%v", v, ok)
	}
	if _, ok := GetUint8(items, TagError); ok {
		t.Fatal("GetUint8 absent should be false")
	}
	if _, ok := Get(items, TagMethod); ok {
		t.Fatal("Get absent should be false")
	}
}

func TestConstants(t *testing.T) {
	// Confirmed against pair_ap/pair-tlv.h:10-32.
	pairs := map[byte]byte{
		TagMethod: 0, TagIdentifier: 1, TagSalt: 2, TagPublicKey: 3,
		TagProof: 4, TagEncryptedData: 5, TagState: 6, TagError: 7,
		TagRetryDelay: 8, TagCertificate: 9, TagSignature: 10, TagPermissions: 11,
		TagFragmentData: 12, TagFragmentLast: 13, TagFlags: 19,
	}
	for k, v := range pairs {
		if k != v {
			t.Fatalf("tag constant mismatch: got %#x want %#x", k, v)
		}
	}
}
