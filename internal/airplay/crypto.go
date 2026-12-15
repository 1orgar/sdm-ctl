package airplay

import (
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"strings"
)

// Standard AirPort Express RSA private key used by AirPlay 1 (RAOP) receivers
// to verify Apple-Challenge and decrypt a=rsaaeskey from macOS/iOS senders.
const raopPrivateKeyPEM = `-----BEGIN RSA PRIVATE KEY-----
MIIEpQIBAAKCAQEA59dE8qLieItsH1WgjrcFRKj6eUWqi+bGLOX1HL3U3GhC/j0Q
g90u3sG/1CUtwC5vOYvfDmFI6oSFXi5ELabWJmT2dKHzBJKa3k9ok+8t9ucRqMd6
DZHJ2YCCLlDRKSKv6kDqnw4UwPdpOMXziC/AMj3Z/lUVX1G7WSHCAWKf1zNS1eLv
qr+boEjXuBOitnZ/bDzPHrTOZz0Dew0uowxf/+sG+NCK3eQJVxqcaJ/vEHKIVd2M
+5qL71yJQ+87X6oV3eaYvt3zWZYD6z5vYTcrtij2VZ9Zmni/UAaHqn9JdsBWLUEp
VviYnhimNVvYFZeCXg/IdTQ+x4IRdiXNv5hEewIDAQABAoIBAQDl8Axy9XfWBLmk
zkEiqoSwF0PsmVrPzH9KsnwLGH+QZlvjWd8SWYGN7u1507HvhF5N3drJoVU3O14n
DY4TFQAaLlJ9VM35AApXaLyY1ERrN7u9ALKd2LUwYhM7Km539O4yUFYikE2nIPsc
EsA5ltpxOgUGCY7b7ez5NtD6nL1ZKauw7aNXmVAvmJTcuPxWmoktF3gDJKK2wxZu
NGcJE0uFQEG4Z3BrWP7yoNuSK3dii2jmlpPHr0O/KnPQtzI3eguhe0TwUem/eYSd
yzMyVx/YpwkzwtYL3sR5k0o9rKQLtvLzfAqdBxBurcizaaA/L0HIgAmOit1GJA2s
aMxTVPNhAoGBAPfgv1oeZxgxmotiCcMXFEQEWflzhWYTsXrhUIuz5jFua39GLS99
ZEErhLdrwj8rDDViRVJ5skOp9zFvlYAHs0xh92ji1E7V/ysnKBfsMrPkk5KSKPrn
jndMoPdevWnVkgJ5jxFuNgxkOLMuG9i53B4yMvDTCRiIPMQ++N2iLDaRAoGBAO9v
//mU8eVkQaoANf0ZoMjW8CN4xwWA2cSEIHkd9AfFkftuv8oyLDCG3ZAf0vrhrrtk
rfa7ef+AUb69DNggq4mHQAYBp7L+k5DKzJrKuO0r+R0YbY9pZD1+/g9dVt91d6LQ
NepUE/yY2PP5CNoFmjedpLHMOPFdVgqDzDFxU8hLAoGBANDrr7xAJbqBjHVwIzQ4
To9pb4BNeqDndk5Qe7fT3+/H1njGaC0/rXE0Qb7q5ySgnsCb3DvAcJyRM9SJ7OKl
Gt0FMSdJD5KG0XPIpAVNwgpXXH5MDJg09KHeh0kXo+QA6viFBi21y340NonnEfdf
54PX4ZGS/Xac1UK+pLkBB+zRAoGAf0AY3H3qKS2lMEI4bzEFoHeK3G895pDaK3TF
BVmD7fV0Zhov17fegFPMwOII8MisYm9ZfT2Z0s5Ro3s5rkt+nvLAdfC/PYPKzTLa
lpGSwomSNYJcB9HNMlmhkGzc1JnLYT4iyUyx6pcZBmCd8bD0iwY/FzcgNDaUmbX9
+XDvRA0CgYEAkE7pIPlE71qvfJQgoA9em0gILAuE4Pu13aKiJnfft7hIjbK+5kyb
3TysZvoyDnb3HOKvInK7vXbKuU4ISgxB2bB3HcYzQMGsz1qJ2gG0N5hvJpzwwhbh
XqFKA4zaaSrw622wDniAK5MlIE0tIAKKP4yxNGjoD2QYjhBGuhvkWKY=
-----END RSA PRIVATE KEY-----`

var raopPrivKey *rsa.PrivateKey

func init() {
	block, _ := pem.Decode([]byte(raopPrivateKeyPEM))
	if block == nil {
		panic("airplay: failed to decode embedded RAOP PEM key")
	}
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		panic("airplay: failed to parse embedded RAOP RSA key: " + err.Error())
	}
	raopPrivKey = key
}

// DecodeBase64Flexible decodes base64 strings with or without trailing '=' padding.
func DecodeBase64Flexible(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	s = strings.TrimRight(s, "=")
	return base64.RawStdEncoding.DecodeString(s)
}

// SignChallenge computes the AirPlay 1 `Apple-Response` header for an `Apple-Challenge`.
// Payload: challenge || localIP (4 or 16 bytes) || mac (6 bytes), zero-padded to >= 32 bytes,
// signed with raw PKCS#1 v1.5 (crypto.Hash(0)) and base64-encoded without '=' padding.
func SignChallenge(challengeB64 string, localIP net.IP, mac [6]byte) (string, error) {
	chal, err := DecodeBase64Flexible(challengeB64)
	if err != nil {
		return "", fmt.Errorf("decode Apple-Challenge: %w", err)
	}

	buf := make([]byte, 0, 48)
	buf = append(buf, chal...)
	if ip4 := localIP.To4(); ip4 != nil {
		buf = append(buf, ip4...)
	} else if ip16 := localIP.To16(); ip16 != nil {
		buf = append(buf, ip16...)
	}
	buf = append(buf, mac[:]...)
	for len(buf) < 32 {
		buf = append(buf, 0)
	}

	sig, err := rsa.SignPKCS1v15(nil, raopPrivKey, crypto.Hash(0), buf)
	if err != nil {
		return "", fmt.Errorf("sign Apple-Challenge: %w", err)
	}
	return base64.RawStdEncoding.EncodeToString(sig), nil
}

// DecryptAESKey decrypts SDP `a=rsaaeskey` using RSA-OAEP-SHA1.
func DecryptAESKey(rsaAESKeyB64 string) ([]byte, error) {
	ct, err := DecodeBase64Flexible(rsaAESKeyB64)
	if err != nil {
		return nil, fmt.Errorf("decode rsaaeskey: %w", err)
	}
	plain, err := rsa.DecryptOAEP(sha1.New(), rand.Reader, raopPrivKey, ct, nil)
	if err != nil {
		return nil, fmt.Errorf("decrypt rsaaeskey: %w", err)
	}
	if len(plain) != 16 {
		return nil, fmt.Errorf("unexpected decrypted AES key length: %d", len(plain))
	}
	return plain, nil
}

// DecryptAudioPayload decrypts an RAOP RTP audio payload in place using AES-128-CBC.
// Per RAOP specification, only complete 16-byte blocks are decrypted; trailing bytes remain plaintext.
func DecryptAudioPayload(payload, aesKey, aesIV []byte) error {
	if len(aesKey) == 0 {
		return nil // unencrypted session (et=0)
	}
	if len(aesKey) != 16 || len(aesIV) != 16 {
		return errors.New("invalid AES-128 key/IV length")
	}
	blockLen := len(payload) &^ 15
	if blockLen == 0 {
		return nil
	}
	blk, err := aes.NewCipher(aesKey)
	if err != nil {
		return err
	}
	mode := cipher.NewCBCDecrypter(blk, aesIV)
	mode.CryptBlocks(payload[:blockLen], payload[:blockLen])
	return nil
}
