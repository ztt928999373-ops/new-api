// Copyright (c) QuantumNous and contributors.
package localops

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"os"
	"path/filepath"

	"github.com/QuantumNous/new-api/pkg/credentialcrypto"
)

var keyringBackupHeader = []byte{'S', 'J', 'K', 'R', 0, 0, 0, 1}

func readBackupKey(path string) ([]byte, error) {
	if !filepath.IsAbs(path) || credentialcrypto.ValidatePrivateArtifact(path, false) != nil {
		return nil, ErrOperation
	}
	b, err := os.ReadFile(path)
	if err != nil || len(b) != 32 {
		clear(b)
		return nil, ErrOperation
	}
	return b, nil
}

func encryptKeyringBackup(state, backupPath, keyPath string) error {
	if !filepath.IsAbs(backupPath) || credentialcrypto.ValidatePrivateArtifact(filepath.Dir(backupPath), true) != nil {
		return ErrOperation
	}
	key, err := readBackupKey(keyPath)
	if err != nil {
		return err
	}
	defer clear(key)
	provider, err := credentialcrypto.NewLocalFileKeyProvider(filepath.Join(state, "supplier.ring"))
	if err != nil {
		return ErrOperation
	}
	plain, err := provider.SnapshotBytes()
	if err != nil {
		return ErrOperation
	}
	defer clear(plain)
	block, err := aes.NewCipher(key)
	if err != nil {
		return ErrOperation
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return ErrOperation
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err = rand.Read(nonce); err != nil {
		return ErrOperation
	}
	result := make([]byte, len(keyringBackupHeader)+2, len(keyringBackupHeader)+2+len(nonce)+len(plain)+aead.Overhead())
	copy(result, keyringBackupHeader)
	binary.BigEndian.PutUint16(result[len(keyringBackupHeader):], uint16(len(nonce)))
	result = append(result, nonce...)
	result = aead.Seal(result, nonce, plain, keyringBackupHeader)
	defer clear(result)
	return writeNew(backupPath, result)
}

func restoreKeyringBackup(state, backupPath, keyPath string) (err error) {
	if !filepath.IsAbs(backupPath) || credentialcrypto.ValidatePrivateArtifact(backupPath, false) != nil {
		return ErrOperation
	}
	info, err := os.Lstat(backupPath)
	if err != nil || info.Size() > (1<<20)+64 {
		return ErrOperation
	}
	key, err := readBackupKey(keyPath)
	if err != nil {
		return err
	}
	defer clear(key)
	encoded, err := os.ReadFile(backupPath)
	if err != nil || len(encoded) < len(keyringBackupHeader)+2 {
		clear(encoded)
		return ErrOperation
	}
	defer clear(encoded)
	if string(encoded[:len(keyringBackupHeader)]) != string(keyringBackupHeader) {
		return ErrOperation
	}
	nonceSize := int(binary.BigEndian.Uint16(encoded[len(keyringBackupHeader):]))
	if nonceSize != 12 || len(encoded) < len(keyringBackupHeader)+2+nonceSize+16 {
		return ErrOperation
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return ErrOperation
	}
	aead, err := cipher.NewGCM(block)
	if err != nil || nonceSize != aead.NonceSize() {
		return ErrOperation
	}
	start := len(keyringBackupHeader) + 2
	nonce, ciphertext := encoded[start:start+nonceSize], encoded[start+nonceSize:]
	plain, err := aead.Open(nil, nonce, ciphertext, keyringBackupHeader)
	if err != nil {
		return ErrOperation
	}
	defer clear(plain)
	ringPath := filepath.Join(state, "supplier.ring")
	f, err := credentialcrypto.CreatePrivateArtifact(ringPath)
	if err != nil {
		return ErrOperation
	}
	_, writeErr := f.Write(plain)
	if writeErr == nil {
		writeErr = f.Sync()
	}
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(ringPath)
		return ErrOperation
	}
	defer func() {
		if err != nil {
			_ = os.Remove(ringPath)
		}
	}()
	provider, err := credentialcrypto.NewLocalFileKeyProvider(ringPath)
	if err != nil {
		return ErrOperation
	}
	if _, err = provider.RotateKEK(context.Background()); err != nil {
		return ErrOperation
	}
	return nil
}
