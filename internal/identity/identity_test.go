package identity

import (
	"path/filepath"
	"testing"
)

func TestCertAndRevocation(t *testing.T) {
	root, _ := Generate()
	other, _ := Generate()
	rc := Issue(root, root.Pub, "root")
	if !rc.CheckSig() {
		t.Fatal("root cert does not verify")
	}
	c := Issue(root, other.Pub, "n1")
	if !c.CheckSig() || c.ID() != other.ID() {
		t.Fatal("member cert does not verify")
	}
	c.Name = "evil"
	if c.CheckSig() {
		t.Fatal("tampered cert verifies")
	}
	r := Revoke(root, other.Pub)
	if !r.Check(root.Pub) || r.Check(other.Pub) {
		t.Fatal("revocation check wrong")
	}
}

func TestKeyAndInvite(t *testing.T) {
	k, _ := Generate()
	p := filepath.Join(t.TempDir(), "key")
	if err := k.Save(p); err != nil {
		t.Fatal(err)
	}
	if err := k.Save(p); err == nil {
		t.Fatal("overwrote key")
	}
	k2, err := Load(p)
	if err != nil || k2.ID() != k.ID() {
		t.Fatal("reload mismatch", err)
	}
	inv := &Invite{Root: k.Pub, Issuer: k.ID(), Addrs: []string{"1.2.3.4:5"}, Secret: NewSecret(16), Exp: 99}
	got, err := DecodeInvite(inv.Encode())
	if err != nil || got.Issuer != inv.Issuer || got.Addrs[0] != "1.2.3.4:5" {
		t.Fatal("invite round trip", err)
	}
	if _, err := DecodeInvite("garbage"); err == nil {
		t.Fatal("accepted garbage")
	}
	if _, err := TLSCertificate(k); err != nil {
		t.Fatal(err)
	}
}
