package secrets

import (
	"fmt"

	"github.com/szatmary/homestead/internal/records"
)

// SealSharePassword seals password under dk as the password of the share
// of id, the record's password field: bound to the share, so that it opens
// as no other's.
func SealSharePassword(dk DataKey, id, password string) ([]byte, error) {
	return Seal(dk, shareSealName(id), []byte(password))
}

// OpenSharePassword opens the password of s with the held key that sealed
// it: ErrNoKey if the keyring holds none.
func (k *Keyring) OpenSharePassword(s records.Share) (string, error) {
	dk, err := k.Get(s.GetDataKeyId())
	if err != nil {
		return "", fmt.Errorf("secrets: open the password of share %s: %w", s.ID, err)
	}
	password, err := Open(dk, shareSealName(s.ID), s.GetPassword())
	if err != nil {
		return "", err
	}
	return string(password), nil
}

// shareSealName is the name a share's password is sealed under, which
// binds it to the share of id.
func shareSealName(id string) string {
	return "share/" + id
}
