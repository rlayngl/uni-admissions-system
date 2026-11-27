package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"strings"
)

type UserIDCrypto struct {
	encryptionKey []byte
	lookupKey     []byte
}

func NewUserIDCrypto(encryptionKeyB64, lookupKeyB64 string) (*UserIDCrypto, error) {
	encryptionKey, err := base64.StdEncoding.DecodeString(encryptionKeyB64)
	if err != nil || len(encryptionKey) != 32 {
		return nil, errors.New("invalid user ID encryption key")
	}

	lookupKey, err := base64.StdEncoding.DecodeString(lookupKeyB64)
	if err != nil || len(lookupKey) != 32 {
		return nil, errors.New("invalid user ID lookup key")
	}
	if hmac.Equal(encryptionKey, lookupKey) {
		return nil, errors.New("user ID encryption and lookup keys must be different")
	}

	return &UserIDCrypto{
		encryptionKey: encryptionKey,
		lookupKey:     lookupKey,
	}, nil
}

func canonicalApplicationID(applicationID string) (string, error) {
	if !validUUID(applicationID) {
		return "", errors.New("invalid application ID")
	}
	return strings.ToLower(applicationID), nil
}

func (c *UserIDCrypto) Encrypt(userID, applicationID string) ([]byte, error) {
	canonicalID, err := canonicalApplicationID(applicationID)
	if err != nil {
		return nil, err
	}

	block, err := aes.NewCipher(c.encryptionKey)
	if err != nil {
		return nil, err
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}

	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}

	// applicationID используется как дополнительный контекст.
	ciphertext := gcm.Seal(nil, nonce, []byte(userID), []byte(canonicalID))

	return append(nonce, ciphertext...), nil
}

func (c *UserIDCrypto) Decrypt(data []byte, applicationID string) (string, error) {
	canonicalID, err := canonicalApplicationID(applicationID)
	if err != nil {
		return "", err
	}

	block, err := aes.NewCipher(c.encryptionKey)
	if err != nil {
		return "", err
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}

	if len(data) < gcm.NonceSize()+gcm.Overhead() {
		return "", errors.New("invalid encrypted user ID")
	}

	nonce := data[:gcm.NonceSize()]
	ciphertext := data[gcm.NonceSize():]

	plaintext, err := gcm.Open(
		nil,
		nonce,
		ciphertext,
		[]byte(canonicalID),
	)
	if err != nil {
		return "", err
	}

	return string(plaintext), nil
}

func (c *UserIDCrypto) Lookup(userID string) []byte {
	mac := hmac.New(sha256.New, c.lookupKey)
	mac.Write([]byte("applications.owner_user_id:v1:" + userID))
	return mac.Sum(nil)
}
