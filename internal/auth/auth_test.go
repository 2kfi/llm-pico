package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

func TestHashKey(t *testing.T) {
	tests := []struct {
		key  string
		want string
	}{
		{"", "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
		{"abc", "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"},
	}
	for _, tt := range tests {
		got := HashKey(tt.key)
		if got != tt.want {
			t.Errorf("HashKey(%q) = %q, want %q", tt.key, got, tt.want)
		}
		if decoded, err := hex.DecodeString(got); err != nil || len(decoded) != sha256.Size {
			t.Errorf("HashKey(%q) = %q is not %d-byte hex", tt.key, got, sha256.Size)
		}
		if got != HashKey(tt.key) {
			t.Errorf("HashKey(%q) is not deterministic", tt.key)
		}
	}
}

func TestPrefixFromKey(t *testing.T) {
	tests := []struct {
		key  string
		want string
	}{
		{"", ""},
		{"sk-1234", "sk-1234"},
		{"abcdefghijkl", "abcdefghijkl"},
		{"abcdefghijklm", "abcdefghijkl..."},
		{"sk-0123456789abcdef", "sk-012345678..."},
	}
	for _, tt := range tests {
		if got := PrefixFromKey(tt.key); got != tt.want {
			t.Errorf("PrefixFromKey(%q) = %q, want %q", tt.key, got, tt.want)
		}
	}
}

func TestExtractBearer(t *testing.T) {
	tests := []struct {
		header string
		want   string
	}{
		{"Bearer token123", "token123"},
		{"Bearer   token123  ", "token123"},
		{"Bearer ", ""},
		{"bearer token123", "token123"},
		{"BEARER token123", "token123"},
		{"Basic abc", ""},
		{"token123", ""},
		{"", ""},
	}
	for _, tt := range tests {
		if got := ExtractBearer(tt.header); got != tt.want {
			t.Errorf("ExtractBearer(%q) = %q, want %q", tt.header, got, tt.want)
		}
	}
}

func TestVerifyHMAC(t *testing.T) {
	const secret = "secret"
	body := []byte(`{"model":"m"}`)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	valid := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	other := hmac.New(sha256.New, []byte("other-secret"))
	other.Write(body)
	wrongSecret := "sha256=" + hex.EncodeToString(other.Sum(nil))

	tests := []struct {
		name      string
		secret    string
		body      []byte
		signature string
		want      bool
	}{
		{"correct", secret, body, valid, true},
		{"wrong secret", "other-secret", body, valid, false},
		{"signature from wrong secret", secret, body, wrongSecret, false},
		{"tampered body", secret, []byte(`{"model":"x"}`), valid, false},
		{"no prefix", secret, body, hex.EncodeToString(mac.Sum(nil)), false},
		{"bad hex", secret, body, "sha256=xyz", false},
		{"empty", secret, body, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := VerifyHMAC(tt.secret, tt.body, tt.signature); got != tt.want {
				t.Errorf("VerifyHMAC() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSecureEqual(t *testing.T) {
	tests := []struct {
		a, b string
		want bool
	}{
		{"same", "same", true},
		{"same", "diff", false},
		{"short", "longer", false},
		{"", "", true},
	}
	for _, tt := range tests {
		if got := secureEqual(tt.a, tt.b); got != tt.want {
			t.Errorf("secureEqual(%q, %q) = %v, want %v", tt.a, tt.b, got, tt.want)
		}
	}
}
