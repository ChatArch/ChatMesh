// Package identity holds node keys, member certificates, revocations,
// invites and the self-signed TLS certificate derived from a node key.
package identity

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strings"
	"time"
)

// Key is a node's ed25519 key pair.
type Key struct {
	Priv ed25519.PrivateKey
	Pub  ed25519.PublicKey
}

// Generate makes a new random key.
func Generate() (*Key, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return &Key{Priv: priv, Pub: pub}, nil
}

// Save writes the key seed as hex with mode 0600. It refuses to overwrite.
func (k *Key) Save(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(hex.EncodeToString(k.Priv.Seed()) + "\n"); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// Load reads a key written by Save.
func Load(path string) (*Key, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	seed, err := hex.DecodeString(strings.TrimSpace(string(b)))
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("key file %s is damaged", path)
	}
	priv := ed25519.NewKeyFromSeed(seed)
	return &Key{Priv: priv, Pub: priv.Public().(ed25519.PublicKey)}, nil
}

// ID is the node ID of this key.
func (k *Key) ID() string { return ID(k.Pub) }

// ID returns the node ID for a public key: hex of the first 8 bytes of its SHA-256.
func ID(pub []byte) string {
	s := sha256.Sum256(pub)
	return hex.EncodeToString(s[:8])
}

// ValidName reports whether s is an acceptable node name.
func ValidName(s string) bool {
	if len(s) == 0 || len(s) > 32 {
		return false
	}
	for _, r := range s {
		ok := r == '-' || r == '_' || r == '.' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if !ok {
			return false
		}
	}
	return true
}

// Cert is a member certificate: issuer vouches that Pub belongs to the network
// under the given name. The root's own certificate is issued by itself.
type Cert struct {
	Pub      []byte `json:"pub"`
	Name     string `json:"name"`
	IssuedAt int64  `json:"issued_at"`
	Issuer   []byte `json:"issuer"`
	Sig      []byte `json:"sig"`
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

func (c *Cert) signed() []byte {
	return []byte(fmt.Sprintf("chatmesh-cert-v1\n%s\n%s\n%d\n%s", b64(c.Pub), c.Name, c.IssuedAt, b64(c.Issuer)))
}

// Issue signs a certificate for pub with the issuer's key.
func Issue(issuer *Key, pub []byte, name string) Cert {
	c := Cert{Pub: append([]byte(nil), pub...), Name: name, IssuedAt: time.Now().Unix(), Issuer: append([]byte(nil), issuer.Pub...)}
	c.Sig = ed25519.Sign(issuer.Priv, c.signed())
	return c
}

// CheckSig verifies the issuer's signature (not the chain).
func (c *Cert) CheckSig() bool {
	return len(c.Issuer) == ed25519.PublicKeySize && len(c.Pub) == ed25519.PublicKeySize &&
		ValidName(c.Name) && ed25519.Verify(c.Issuer, c.signed(), c.Sig)
}

// ID is the node ID of the certified key.
func (c *Cert) ID() string { return ID(c.Pub) }

// Revocation removes a member. Only the root may sign one.
type Revocation struct {
	Pub []byte `json:"pub"`
	At  int64  `json:"at"`
	Sig []byte `json:"sig"`
}

func (r *Revocation) signed() []byte {
	return []byte(fmt.Sprintf("chatmesh-revoke-v1\n%s\n%d", b64(r.Pub), r.At))
}

// Revoke signs a revocation of pub with the root key.
func Revoke(root *Key, pub []byte) Revocation {
	r := Revocation{Pub: append([]byte(nil), pub...), At: time.Now().Unix()}
	r.Sig = ed25519.Sign(root.Priv, r.signed())
	return r
}

// Check verifies the revocation against the root public key.
func (r *Revocation) Check(root []byte) bool {
	return len(root) == ed25519.PublicKeySize && ed25519.Verify(root, r.signed(), r.Sig)
}

// Invite is a one-time admission ticket.
type Invite struct {
	Root   []byte   `json:"root"`
	Issuer string   `json:"issuer"`
	Addrs  []string `json:"addrs"`
	Secret []byte   `json:"secret"`
	Exp    int64    `json:"exp"`
}

const invitePrefix = "chatmesh1-"

// Encode renders the invite as one copyable string.
func (i *Invite) Encode() string {
	b, _ := json.Marshal(i)
	return invitePrefix + base64.RawURLEncoding.EncodeToString(b)
}

// DecodeInvite parses an invite string.
func DecodeInvite(s string) (*Invite, error) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, invitePrefix) {
		return nil, errors.New("this is not a chatmesh invite (it should start with " + invitePrefix + ")")
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(s, invitePrefix))
	if err != nil {
		return nil, errors.New("the invite is damaged (base64)")
	}
	var inv Invite
	if err := json.Unmarshal(b, &inv); err != nil {
		return nil, errors.New("the invite is damaged (json)")
	}
	if len(inv.Root) != ed25519.PublicKeySize || len(inv.Secret) == 0 {
		return nil, errors.New("the invite is incomplete")
	}
	return &inv, nil
}

// NewSecret returns n random bytes.
func NewSecret(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}

// TLSCertificate builds a self-signed TLS certificate from the node key.
func TLSCertificate(k *Key) (tls.Certificate, error) {
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "chatmesh-" + k.ID()},
		NotBefore:    time.Now().Add(-24 * time.Hour),
		NotAfter:     time.Now().Add(50 * 365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, k.Pub, k.Priv)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k.Priv}, nil
}
