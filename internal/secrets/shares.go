package secrets

import (
	"fmt"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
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

// ShareLogins returns how a node logs in to each share in s, by ID, with
// its password opened, but for the shares whose password k can't open,
// which it returns apart, with why: a node made leader-eligible holds no key
// until one is wrapped for it. An error is the store's, or a record that
// records.Check refuses.
func (k *Keyring) ShareLogins(s *store.Store) (logins map[string]*pb.ShareLogin, unopened map[string]error, err error) {
	all, err := records.Shares(s)
	if err != nil {
		return nil, nil, err
	}
	logins, unopened = map[string]*pb.ShareLogin{}, map[string]error{}
	for _, sh := range all {
		password, err := k.OpenSharePassword(sh)
		if err != nil {
			unopened[sh.ID] = err
			continue
		}
		logins[sh.ID] = &pb.ShareLogin{Id: sh.ID, Name: sh.GetName(), Machine: sh.GetMachine(), Share: sh.GetShare(), User: sh.GetUser(), Password: password}
	}
	return logins, unopened, nil
}

// shareSealName is the name a share's password is sealed under, which
// binds it to the share of id.
func shareSealName(id string) string {
	return "share/" + id
}
