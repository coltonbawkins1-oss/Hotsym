package demo

import (
	"bytes"
	"crypto/ed25519"
	"errors"
)

var (
	dotSep    = []byte(".")
	ErrBadSig = errors.New("bad signature")
)

func VerifySignature(tok []byte, key ed25519.PublicKey, sig []byte) error {
	idx := bytes.LastIndex(tok, dotSep)
	if idx <= 0 {
		return ErrBadSig
	}
	// Base: zero-copy sub-slice, 0 allocs/op
	msg := tok[:idx]
	if !ed25519.Verify(key, msg, sig) {
		return ErrBadSig
	}
	return nil
}
