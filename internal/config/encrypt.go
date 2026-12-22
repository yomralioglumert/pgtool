package config

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"
)

// Servers and containers have no keychain. With PGTOOL_SECRET_KEY set, secrets
// are stored in the config file encrypted with AES-256-GCM instead.
const encPrefix = "enc:v1:"

const minSecretKey = 16

// Encrypted reports whether secrets are encrypted with PGTOOL_SECRET_KEY.
func Encrypted() bool { return os.Getenv("PGTOOL_SECRET_KEY") != "" }

func secretAEAD() (cipher.AEAD, error) {
	k := os.Getenv("PGTOOL_SECRET_KEY")
	if k == "" {
		return nil, errors.New("this password was saved with PGTOOL_SECRET_KEY, which is not set now")
	}
	if len(k) < minSecretKey {
		return nil, fmt.Errorf("PGTOOL_SECRET_KEY needs at least %d characters, a random value such as from: openssl rand -hex 32", minSecretKey)
	}
	key, err := hkdf.Key(sha256.New, []byte(k), nil, "pgtool config secrets", 32)
	if err != nil {
		return nil, err
	}
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(b)
}

func encrypt(s string) (string, error) {
	a, err := secretAEAD()
	if err != nil {
		return "", err
	}
	return encPrefix + base64.StdEncoding.EncodeToString(a.Seal(nil, nil, []byte(s), nil)), nil
}

func decrypt(s string) (string, error) {
	a, err := secretAEAD()
	if err != nil {
		return "", err
	}
	b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(s, encPrefix))
	if err == nil {
		b, err = a.Open(nil, nil, b, nil)
	}
	if err != nil {
		return "", errors.New("a saved password cannot be decrypted: PGTOOL_SECRET_KEY is not the key it was saved with")
	}
	return string(b), nil
}

// EncryptSaved encrypts secrets that an earlier version, or a run without the
// key, left as plain text. Without PGTOOL_SECRET_KEY it does nothing.
func EncryptSaved() error {
	if !Encrypted() {
		return nil
	}
	if _, err := secretAEAD(); err != nil {
		return err
	}
	c, err := Load()
	if err != nil || c.PlainSecrets() == 0 {
		return err
	}
	return Update(func(*Config) error { return nil })
}
