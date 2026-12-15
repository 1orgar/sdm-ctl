package airplay

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"encoding/base64"
	"net"
	"testing"
)

func TestRAOPCryptoSignAndDecrypt(t *testing.T) {
	// 1. Apple-Challenge -> Apple-Response signature (2048-bit RSA = 256-byte sig)
	chal := base64.RawStdEncoding.EncodeToString([]byte("0123456789abcdef"))
	resp, err := SignChallenge(chal, net.ParseIP("192.0.2.10"), [6]byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF})
	if err != nil {
		t.Fatalf("SignChallenge: %v", err)
	}
	sigBytes, err := DecodeBase64Flexible(resp)
	if err != nil {
		t.Fatalf("decode Apple-Response: %v", err)
	}
	if len(sigBytes) != 256 {
		t.Fatalf("expected 256-byte RSA-2048 signature, got %d", len(sigBytes))
	}

	// 2. RSA-OAEP-SHA1 round-trip for a=rsaaeskey
	aesKey := []byte("0123456789abcdef")
	ct, err := rsa.EncryptOAEP(sha1.New(), rand.Reader, &raopPrivKey.PublicKey, aesKey, nil)
	if err != nil {
		t.Fatal(err)
	}
	gotKey, err := DecryptAESKey(base64.RawStdEncoding.EncodeToString(ct))
	if err != nil {
		t.Fatalf("DecryptAESKey: %v", err)
	}
	if !bytes.Equal(gotKey, aesKey) {
		t.Fatalf("decrypted key mismatch: got %x, want %x", gotKey, aesKey)
	}

	// 3. AES-128-CBC payload decrypt (35 bytes = 32 encrypted + 3 plaintext tail)
	iv := []byte("fedcba9876543210")
	plain := make([]byte, 35)
	for i := range plain {
		plain[i] = byte(i + 1)
	}
	encrypted := append([]byte(nil), plain...)
	blk, _ := aes.NewCipher(aesKey)
	cipher.NewCBCEncrypter(blk, iv).CryptBlocks(encrypted[:32], encrypted[:32])

	if err := DecryptAudioPayload(encrypted, aesKey, iv); err != nil {
		t.Fatalf("DecryptAudioPayload: %v", err)
	}
	if !bytes.Equal(encrypted, plain) {
		t.Fatalf("decrypted payload mismatch:\ngot:  %x\nwant: %x", encrypted, plain)
	}
}
