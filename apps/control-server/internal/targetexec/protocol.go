// Package targetexec implements the workspace guard helper protocol.
package targetexec

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
)

const ProtocolVersion = 1

var (
	ErrProtocol  = errors.New("unsupported target execution protocol")
	ErrAuthority = errors.New("target execution authorization is stale or revoked")
	ErrConflict  = errors.New("target execution identity conflicts with durable facts")
	ErrNotQuiet  = errors.New("target resources are not confirmed quiescent")
	ErrClosed    = errors.New("target execution store is closed or requires recovery")
	ErrLimit     = errors.New("target execution payload exceeds protocol limit")
)

func hashBytes(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func validID(value string) bool {
	if len(value) == 0 || len(value) > 128 || value == "." || value == ".." {
		return false
	}
	for _, c := range value {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

func validHash(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	raw, err := hex.DecodeString(value)
	return err == nil && len(raw) == sha256.Size
}
