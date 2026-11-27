package main

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestValidUUID(t *testing.T) {
	valid := []string{
		"11111111-1111-4111-8111-111111111111",
		"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
	}
	for _, value := range valid {
		if !validUUID(value) {
			t.Errorf("validUUID(%q) = false", value)
		}
	}
	invalid := []string{
		"", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaZ",
		"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa",
	}
	for _, value := range invalid {
		if validUUID(value) {
			t.Errorf("validUUID(%q) = true", value)
		}
	}
}

func TestDecodeRejectsUnknownFieldsAndTrailingJSON(t *testing.T) {
	type request struct {
		Name string `json:"name"`
	}
	cases := []struct {
		name, body string
		wantErr    bool
	}{
		{"valid", `{"name":"ok"}`, false},
		{"unknown field", `{"name":"ok","role":"ADMIN"}`, true},
		{"trailing value", `{"name":"ok"} {"name":"second"}`, true},
		{"malformed", `{"name":`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("POST", "/", strings.NewReader(tc.body))
			w := httptest.NewRecorder()
			var dst request
			err := decode(w, r, &dst)
			if (err != nil) != tc.wantErr {
				t.Fatalf("decode error = %v; wantErr=%t", err, tc.wantErr)
			}
		})
	}
}

func TestArgon2idVerifier(t *testing.T) {
	pepper := []byte("this-is-a-test-pepper-of-at-least-32-bytes")
	verifier, err := hashPassword("Example-password-2026!", pepper)
	if err != nil {
		t.Fatalf("hashPassword: %v", err)
	}
	if !strings.HasPrefix(verifier, "$argon2id$v=19$m=65536,t=3,p=2$") {
		t.Fatalf("unexpected verifier profile: %q", verifier)
	}
	if !verifyPassword("Example-password-2026!", pepper, verifier) {
		t.Fatal("valid password was rejected")
	}
	if verifyPassword("wrong-password", pepper, verifier) {
		t.Fatal("invalid password was accepted")
	}
	if verifyPassword("Example-password-2026!", []byte("different-pepper-at-least-32-bytes"), verifier) {
		t.Fatal("wrong pepper was accepted")
	}
}

func newTestUserIDCrypto(t *testing.T) *UserIDCrypto {
	t.Helper()
	encryptionKey := make([]byte, 32)
	lookupKey := make([]byte, 32)
	if _, err := rand.Read(encryptionKey); err != nil {
		t.Fatalf("generate encryption key: %v", err)
	}
	if _, err := rand.Read(lookupKey); err != nil {
		t.Fatalf("generate lookup key: %v", err)
	}
	crypto, err := NewUserIDCrypto(
		base64.StdEncoding.EncodeToString(encryptionKey),
		base64.StdEncoding.EncodeToString(lookupKey),
	)
	if err != nil {
		t.Fatalf("NewUserIDCrypto: %v", err)
	}
	return crypto
}

func TestUserIDCryptoCanonicalizesApplicationUUIDForAAD(t *testing.T) {
	crypto := newTestUserIDCrypto(t)
	userID := "11111111-1111-4111-8111-111111111111"
	applicationID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	upperApplicationID := strings.ToUpper(applicationID)

	ciphertext, err := crypto.Encrypt(userID, applicationID)
	if err != nil {
		t.Fatalf("Encrypt lower-case UUID: %v", err)
	}
	got, err := crypto.Decrypt(ciphertext, upperApplicationID)
	if err != nil {
		t.Fatalf("Decrypt with upper-case UUID: %v", err)
	}
	if got != userID {
		t.Fatalf("Decrypt = %q; want %q", got, userID)
	}

	ciphertextUpper, err := crypto.Encrypt(userID, upperApplicationID)
	if err != nil {
		t.Fatalf("Encrypt upper-case UUID: %v", err)
	}
	got, err = crypto.Decrypt(ciphertextUpper, applicationID)
	if err != nil {
		t.Fatalf("Decrypt upper-encrypted UUID using lower-case UUID: %v", err)
	}
	if got != userID {
		t.Fatalf("Decrypt = %q; want %q", got, userID)
	}

	if _, err := crypto.Decrypt(ciphertext, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"); err == nil {
		t.Fatal("ciphertext was accepted with a different application UUID")
	}
	if _, err := crypto.Encrypt(userID, "not-a-uuid"); err == nil {
		t.Fatal("Encrypt accepted an invalid application UUID")
	}
}

func TestNewUserIDCryptoRejectsIdenticalKeys(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x42}, 32))
	if _, err := NewUserIDCrypto(key, key); err == nil {
		t.Fatal("identical encryption and lookup keys were accepted")
	}
}

func TestValidRecoveryCode(t *testing.T) {
	valid := strings.Repeat("a1", 24)
	if !validRecoveryCode(valid) {
		t.Fatal("valid 48-character lowercase hexadecimal recovery code was rejected")
	}
	invalidValues := []string{"", "abc", strings.Repeat("G", 48), strings.Repeat("a", 47), strings.Repeat("a", 49), strings.Repeat("a", 47) + "\n"}
	for _, value := range invalidValues {
		if validRecoveryCode(value) {
			t.Errorf("invalid recovery code %q was accepted", value)
		}
	}
}
