package config

import (
	"encoding/json"
	"errors"
	"io"
	"os"

	"github.com/apet97/wrongendpoint/internal/secrets"
)

// EncryptionBox keeps the installation identity key separate from the
// encryption keyring when a protected keyring file is provided.
func (c *Config) EncryptionBox() (*secrets.Box, error) {
	if c.KeyringFile == "" {
		return secrets.New(c.SecretKey)
	}
	f, err := os.Open(c.KeyringFile)
	if err != nil {
		return nil, errors.New("cannot open encryption keyring")
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil || !stat.Mode().IsRegular() || stat.Mode().Perm()&0o077 != 0 || stat.Size() > 16<<10 {
		return nil, errors.New("encryption keyring requires a private regular file under 16 KiB")
	}
	var doc struct {
		Active uint32            `json:"active"`
		Keys   map[uint32][]byte `json:"keys"`
	}
	d := json.NewDecoder(io.LimitReader(f, (16<<10)+1))
	d.DisallowUnknownFields()
	if err := d.Decode(&doc); err != nil {
		return nil, errors.New("invalid encryption keyring")
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return nil, errors.New("invalid trailing encryption keyring data")
	}
	return secrets.NewKeyring(doc.Active, doc.Keys)
}
