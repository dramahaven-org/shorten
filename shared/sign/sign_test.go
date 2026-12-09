package sign

import "testing"

func TestHMACSHA1Base64(t *testing.T) {
	// Deterministic and stable: 20-byte SHA-1 digest base64-encoded.
	got := HMACSHA1Base64("a1d40a30e38a6b19", []byte(`{"a":1}`))
	if got == "" || len(got) != 28 {
		t.Fatalf("unexpected length %d (%q)", len(got), got)
	}
	if again := HMACSHA1Base64("a1d40a30e38a6b19", []byte(`{"a":1}`)); again != got {
		t.Fatal("not deterministic")
	}
	if other := HMACSHA1Base64("a1d40a30e38a6b19", []byte(`{"a":2}`)); other == got {
		t.Fatal("different body produced same signature")
	}
	if other := HMACSHA1Base64("different-key", []byte(`{"a":1}`)); other == got {
		t.Fatal("different key produced same signature")
	}
}

func TestMD5Hex(t *testing.T) {
	// md5("abc") is a well-known value.
	if got := MD5HexString("abc"); got != "900150983cd24fb0d6963f7d28e17f72" {
		t.Fatalf("md5(abc) = %q", got)
	}
	if got := MD5Hex(nil); got != "d41d8cd98f00b204e9800998ecf8427e" {
		t.Fatalf("md5(\"\") = %q", got)
	}
}
