// Package providerio implements the MSP side of explicitly configured provider
// integration contracts. It does not infer support from a legacy PDP endpoint.
package providerio

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"

	"github.com/filecoin-project/rhizome/internal/piececid"
)

var ErrNotConfigured = errors.New("provider operation is not configured")

// Signer issues asymmetric MSP grants. Providers verify EdDSA with the
// configured public key for the issuer and key ID.
type Signer struct {
	issuer string
	header string
	key    ed25519.PrivateKey
}

func NewSigner(issuer, keyID string, key ed25519.PrivateKey) (*Signer, error) {
	if issuer == "" || keyID == "" || len(key) != ed25519.PrivateKeySize {
		return nil, errors.New("issuer, key ID and Ed25519 private key are required")
	}
	header, err := json.Marshal(struct {
		Algorithm string `json:"alg"`
		Type      string `json:"typ"`
		KeyID     string `json:"kid"`
	}{"EdDSA", "JWT", keyID})
	if err != nil {
		return nil, err
	}
	return &Signer{issuer: issuer, header: base64.RawURLEncoding.EncodeToString(header), key: append(ed25519.PrivateKey(nil), key...)}, nil
}

type CreationGrant struct {
	Audience  string
	UploadID  string
	Client    string // Optional authenticated client, not the configured payer.
	MaxSize   uint64
	Size      *uint64
	PieceCID  string
	ExpiresAt time.Time
}

// UploadCreationGrant authorizes tus Creation, not subsequent resource access.
// The SDK sends this grant directly to the configured provider creation URL.
func (s *Signer) UploadCreationGrant(g CreationGrant) (string, error) {
	if g.UploadID == "" || g.MaxSize == 0 || (g.Size != nil && (*g.Size == 0 || *g.Size > g.MaxSize)) {
		return "", errors.New("invalid upload grant constraints")
	}
	if g.PieceCID != "" {
		piece, err := piececid.ParseText(g.PieceCID)
		if err != nil || piece.String() != g.PieceCID || g.Size == nil || uint64(piece.RawSize()) != *g.Size {
			return "", errors.New("upload grant PieceCID does not match the expected size")
		}
	}
	return s.sign(g.Audience, g.ExpiresAt, grantClaims{
		Operation: "tus.create", UploadID: g.UploadID, Subject: g.Client, MaxSize: g.MaxSize, Size: g.Size, PieceCID: g.PieceCID,
	})
}

type grantClaims struct {
	Issuer        string  `json:"iss"`
	Audience      string  `json:"aud"`
	ExpiresAt     int64   `json:"exp"`
	Operation     string  `json:"op"`
	Subject       string  `json:"sub,omitempty"`
	UploadID      string  `json:"uploadId,omitempty"`
	TransferID    string  `json:"transferId,omitempty"`
	RequestDigest string  `json:"requestDigest,omitempty"` // Lowercase SHA-256 hex of the exact JSON request.
	MaxSize       uint64  `json:"maxSize,omitempty"`
	Size          *uint64 `json:"size,omitempty"`
	PieceCID      string  `json:"pieceCid,omitempty"`
}

func (s *Signer) sign(audience string, expiresAt time.Time, claims grantClaims) (string, error) {
	if s == nil || len(s.key) != ed25519.PrivateKeySize {
		return "", ErrNotConfigured
	}
	if audience == "" || expiresAt.Unix() <= time.Now().Unix() {
		return "", errors.New("provider audience and future grant expiration are required")
	}
	claims.Issuer, claims.Audience, claims.ExpiresAt = s.issuer, audience, expiresAt.Unix()
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	unsigned := s.header + "." + base64.RawURLEncoding.EncodeToString(payload)
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(s.key, []byte(unsigned))), nil
}
