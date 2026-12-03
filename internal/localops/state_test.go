// Copyright (c) QuantumNous and contributors.
package localops

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/internal/totpops"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/credentialcrypto"
	"github.com/QuantumNous/new-api/service/credentials"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestLocalInstallBackupRestore(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "source")
	require.NoError(t, Initialize(source, "test"))
	require.NoError(t, Check(source))
	before, err := fileHash(filepath.Join(source, ringName))
	require.NoError(t, err)
	require.Error(t, Initialize(source, "test"))
	after, err := fileHash(filepath.Join(source, ringName))
	require.NoError(t, err)
	require.Equal(t, before, after, "never replace an existing ring")
	p, err := credentialcrypto.NewLocalFileKeyProvider(filepath.Join(source, ringName))
	require.NoError(t, err)
	oldVersion, err := p.GetKeyVersion(context.Background())
	require.NoError(t, err)
	db, closeDB, err := openDatabase(filepath.Join(source, databaseName))
	require.NoError(t, err)
	store := &credentials.Store{DB: db, Environment: "test", ProviderID: "local-test", Provider: p}
	actor := credentials.Principal{TenantID: "default", UserID: "synthetic-operator", PlatformOperator: true}
	admin := model.User{Id: 7001, Username: "synthetic-admin", Password: "synthetic-password-hash", Role: common.RoleRootUser, Status: common.UserStatusEnabled, Quota: 4200, UsedQuota: 17}
	require.NoError(t, db.Create(&admin).Error)
	apiToken := model.Token{Id: 7002, UserId: admin.Id, Key: "sk-synthetic-migration-token", Status: common.TokenStatusEnabled, Name: "migration-check", RemainQuota: 3100, UsedQuota: 23, Group: "default"}
	require.NoError(t, db.Create(&apiToken).Error)
	active, err := store.Create(context.Background(), actor, true, "openai", "api_key", "relay", []byte("synthetic-recovery-active"))
	require.NoError(t, err)
	revoked, err := store.Create(context.Background(), actor, true, "openai", "api_key", "relay", []byte("synthetic-recovery-revoked"))
	require.NoError(t, err)
	require.NoError(t, store.SetStatus(context.Background(), actor, revoked.ID, 1, "revoked"))
	ch := model.Channel{Name: "synthetic-recovery-channel", Type: constant.ChannelTypeOpenAI, CredentialRef: active.ID, Status: common.ChannelStatusManuallyDisabled, Group: "openai-pilot", Models: "synthetic-model"}
	require.NoError(t, db.Create(&ch).Error)
	require.NoError(t, db.Create(&model.Ability{ChannelId: ch.Id, Group: ch.Group, Model: ch.Models, Enabled: false}).Error)
	policy := model.UpstreamBudget{ChannelID: ch.Id, Enabled: true, LimitMicros: 100, AttemptCeilingMicros: 10, Model: "synthetic-model", MaxRequestBytes: 4096, MaxOutputTokens: 32, ValidUntil: time.Now().Unix() + 3600, CeilingConfirmed: true, CostBasisHash: strings.Repeat("a", 64)}
	require.NoError(t, model.ConfigureUpstreamBudget(context.Background(), db, policy, 0))
	policy.Revision = 1
	reservation, err := model.ReserveUpstreamCost(context.Background(), db, policy)
	require.NoError(t, err)
	estimate := int64(1)
	bill, err := model.ImportSupplierCost(context.Background(), db, ch.Id, model.SupplierCostInput{Account: "synthetic-recovery-account", Bill: "synthetic-recovery-bill", Line: "one", Currency: "USD", ReservationID: reservation.ID, ActualMicros: 1, EstimatedMicros: &estimate, Evidence: "synthetic-recovery-evidence", Confirmed: true})
	require.NoError(t, err)
	require.Equal(t, "in_flight", bill.State)
	payload, err := common.Marshal([]map[string]any{{"Organization": "synthetic-org", "Project": "synthetic-project", "Start": 100, "End": 200, "USDmicros": 7}})
	require.NoError(t, err)
	digest := sha256.Sum256(payload)
	version := model.AggregateCostVersion{ID: strings.Repeat("b", 64), Scope: strings.Repeat("c", 64), Revision: 1, Digest: fmt.Sprintf("%x", digest), Payload: string(payload), State: "initial_mock_observation"}
	require.NoError(t, db.Create(&model.AggregateCostHead{Scope: version.Scope, Revision: 1, Digest: version.Digest}).Error)
	require.NoError(t, db.Create(&version).Error)
	// Model an earlier supported snapshot missing an additive business table.
	require.NoError(t, db.Migrator().DropTable(&model.LoginEncryptionKey{}))
	closeDB()
	oldManifest, err := readManifest(filepath.Join(source, readyName))
	require.NoError(t, err)
	oldManifest.Build = "synthetic-previous-build"
	require.NoError(t, os.Remove(filepath.Join(source, readyName)))
	require.NoError(t, saveManifest(filepath.Join(source, readyName), oldManifest))
	handled, release, err := Dispatch([]string{"new-api", "serve", "--state", source})
	require.True(t, handled)
	require.Nil(t, release)
	require.Error(t, err, "a different binary must use staged restore instead of in-place migration")
	databaseDir, keyDir := filepath.Join(root, "database-backups"), filepath.Join(root, "key-backups")
	require.NoError(t, credentialcrypto.InitializeLocalDirectory(databaseDir))
	require.NoError(t, credentialcrypto.InitializeLocalDirectory(keyDir))
	databaseBackup, keyBackup := filepath.Join(databaseDir, "snapshot.sqlite"), filepath.Join(keyDir, "snapshot.ring")
	require.NoError(t, Backup(source, databaseBackup, keyBackup))
	require.Error(t, Backup(source, databaseBackup, keyBackup))
	target := filepath.Join(root, "restored")
	require.NoError(t, Restore(target, databaseBackup, keyBackup))
	require.NoError(t, Check(target))
	newManifest, err := readManifest(filepath.Join(target, readyName))
	require.NoError(t, err)
	require.Equal(t, common.Version, newManifest.Build)
	recovered, err := credentialcrypto.NewLocalFileKeyProvider(filepath.Join(target, ringName))
	require.NoError(t, err)
	newVersion, err := recovered.GetKeyVersion(context.Background())
	require.NoError(t, err)
	require.NotEqual(t, oldVersion, newVersion, "restores must rotate the active KEK before writes")
	restoredDB, closeRestored, err := openDatabase(filepath.Join(target, databaseName))
	require.NoError(t, err)
	defer closeRestored()
	require.True(t, restoredDB.Migrator().HasTable(&model.LoginEncryptionKey{}), "staged upgrade recreates additive table")
	var restoredAdmin model.User
	require.NoError(t, restoredDB.First(&restoredAdmin, admin.Id).Error)
	require.Equal(t, admin.Username, restoredAdmin.Username)
	require.Equal(t, admin.Quota, restoredAdmin.Quota)
	require.Equal(t, admin.UsedQuota, restoredAdmin.UsedQuota)
	var restoredToken model.Token
	require.NoError(t, restoredDB.First(&restoredToken, apiToken.Id).Error)
	require.Equal(t, apiToken.Key, restoredToken.Key)
	require.Equal(t, apiToken.RemainQuota, restoredToken.RemainQuota)
	require.Equal(t, apiToken.UsedQuota, restoredToken.UsedQuota)
	restoredStore := &credentials.Store{DB: restoredDB, Environment: "test", ProviderID: "local-test", Provider: recovered}
	resolver := &credentials.Resolver{Environment: "test", Repository: restoredStore, Providers: map[string]credentialcrypto.KeyProvider{"local-test": recovered}, Audit: restoredStore}
	require.NoError(t, resolver.WithCredential(context.Background(), actor, active.ID, 1, "relay", func(secret []byte) error { require.Equal(t, "synthetic-recovery-active", string(secret)); return nil }))
	used := false
	require.Error(t, resolver.WithCredential(context.Background(), actor, revoked.ID, 1, "relay", func([]byte) error { used = true; return nil }))
	require.False(t, used)
	var saved model.Channel
	require.NoError(t, restoredDB.First(&saved, ch.Id).Error)
	require.Empty(t, saved.Key)
	require.Equal(t, active.ID, saved.CredentialRef)
	require.Equal(t, common.ChannelStatusManuallyDisabled, saved.Status)
	require.True(t, saved.UpstreamBudgetEnabled)
	var restoredBudget model.UpstreamBudget
	require.NoError(t, restoredDB.First(&restoredBudget, "channel_id = ?", ch.Id).Error)
	require.False(t, restoredBudget.Enabled, "restoring an old snapshot must not reopen a payable budget")
	require.EqualValues(t, 10, restoredBudget.HeldMicros, "restore never releases in-flight liability")
	require.True(t, restoredBudget.ReconciliationFrozen)
	var restoredBill model.SupplierCostStatement
	require.NoError(t, restoredDB.First(&restoredBill, "id = ?", bill.ID).Error)
	require.Equal(t, "attempt_not_finished", restoredBill.Alert)
	var restoredVersion model.AggregateCostVersion
	require.NoError(t, restoredDB.First(&restoredVersion, "id = ?", version.ID).Error)
	require.Equal(t, version.Payload, restoredVersion.Payload)
	require.Error(t, Restore(target, databaseBackup, keyBackup))
	// A fresh post-restore write and second backup are safe with the new KEK.
	_, err = restoredStore.Create(context.Background(), actor, true, "openai", "api_key", "relay", []byte("synthetic-post-restore"))
	require.NoError(t, err)
}

func TestDeploymentKeyringCommandsInitializeCheckAndRotate(t *testing.T) {
	state := filepath.Join(t.TempDir(), "credential-keyring")
	require.NoError(t, credentialcrypto.InitializeLocalDirectory(state))
	_, _, err := Dispatch([]string{"new-api", "keyring-init", "--state", state})
	require.NoError(t, err)
	_, _, err = Dispatch([]string{"new-api", "keyring-check", "--state", state})
	require.NoError(t, err)
	_, _, err = Dispatch([]string{"new-api", "keyring-init", "--state", state})
	require.Error(t, err, "initialization must not replace an existing keyring")

	path := filepath.Join(state, "supplier.ring")
	provider, err := credentialcrypto.NewLocalFileKeyProvider(path)
	require.NoError(t, err)
	identity := credentialcrypto.Identity{Environment: "production", TenantID: "default", OwnerType: "platform", OwnerID: "operator", CredentialID: "synthetic-credential", Provider: "bailian", CredentialType: "api_key", Purpose: "relay", Version: 1}
	envelope, err := credentialcrypto.Seal(context.Background(), provider, "local-production", identity, []byte("synthetic-api-key"))
	require.NoError(t, err)
	_, _, err = Dispatch([]string{"new-api", "keyring-rotate", "--state", state})
	require.NoError(t, err)
	provider, err = credentialcrypto.NewLocalFileKeyProvider(path)
	require.NoError(t, err)
	plaintext, err := credentialcrypto.Open(context.Background(), provider, "local-production", identity, envelope)
	require.NoError(t, err)
	require.Equal(t, "synthetic-api-key", string(plaintext))
	clear(plaintext)

	backupDir := filepath.Join(t.TempDir(), "keyring-backups")
	require.NoError(t, credentialcrypto.InitializeLocalDirectory(backupDir))
	backupFile := filepath.Join(backupDir, "supplier.ring")
	backupKeyDir := filepath.Join(t.TempDir(), "backup-key")
	require.NoError(t, credentialcrypto.InitializeLocalDirectory(backupKeyDir))
	backupKey := filepath.Join(backupKeyDir, "key")
	require.NoError(t, os.WriteFile(backupKey, []byte("0123456789abcdef0123456789abcdef"), 0600))
	_, _, err = Dispatch([]string{"new-api", "keyring-backup", "--state", state, "--key-backup", backupFile, "--key-file", backupKey})
	require.NoError(t, err)
	encoded, err := os.ReadFile(backupFile)
	require.NoError(t, err)
	require.True(t, bytes.HasPrefix(encoded, keyringBackupHeader))
	require.NotContains(t, string(encoded), "synthetic-api-key", "backup must not contain plaintext credential material")

	restoredDir := filepath.Join(t.TempDir(), "restored-keyring")
	require.NoError(t, credentialcrypto.InitializeLocalDirectory(restoredDir))
	_, _, err = Dispatch([]string{"new-api", "keyring-restore", "--state", restoredDir, "--key-backup", backupFile, "--key-file", backupKey})
	require.NoError(t, err)
	restored, err := credentialcrypto.NewLocalFileKeyProvider(filepath.Join(restoredDir, "supplier.ring"))
	require.NoError(t, err)
	plaintext, err = credentialcrypto.Open(context.Background(), restored, "local-production", identity, envelope)
	require.NoError(t, err)
	require.Equal(t, "synthetic-api-key", string(plaintext))
	clear(plaintext)
	_, _, err = Dispatch([]string{"new-api", "keyring-backup", "--state", state, "--key-backup", filepath.Join(state, "nested.ring"), "--key-file", backupKey})
	require.Error(t, err, "keyring backups must be stored separately from active state")

	wrongKey := filepath.Join(backupKeyDir, "wrong")
	require.NoError(t, os.WriteFile(wrongKey, []byte("abcdef0123456789abcdef0123456789"), 0600))
	wrongRestore := filepath.Join(t.TempDir(), "wrong-restore")
	require.NoError(t, credentialcrypto.InitializeLocalDirectory(wrongRestore))
	_, _, err = Dispatch([]string{"new-api", "keyring-restore", "--state", wrongRestore, "--key-backup", backupFile, "--key-file", wrongKey})
	require.Error(t, err, "wrong encryption key must fail closed")
	_, err = os.Stat(filepath.Join(wrongRestore, "supplier.ring"))
	require.True(t, os.IsNotExist(err), "failed restore must not leave a keyring")

	tampered := filepath.Join(backupDir, "tampered.ring")
	require.NoError(t, os.WriteFile(tampered, append([]byte(nil), encoded...), 0600))
	encoded[len(encoded)-1] ^= 1
	require.NoError(t, os.WriteFile(tampered, encoded, 0600))
	tamperedRestore := filepath.Join(t.TempDir(), "tampered-restore")
	require.NoError(t, credentialcrypto.InitializeLocalDirectory(tamperedRestore))
	_, _, err = Dispatch([]string{"new-api", "keyring-restore", "--state", tamperedRestore, "--key-backup", tampered, "--key-file", backupKey})
	require.Error(t, err, "tampered ciphertext must fail authentication")
	unsupported := filepath.Join(backupDir, "unsupported.ring")
	encoded[7] = 2
	require.NoError(t, os.WriteFile(unsupported, encoded, 0600))
	unsupportedRestore := filepath.Join(t.TempDir(), "unsupported-restore")
	require.NoError(t, credentialcrypto.InitializeLocalDirectory(unsupportedRestore))
	_, _, err = Dispatch([]string{"new-api", "keyring-restore", "--state", unsupportedRestore, "--key-backup", unsupported, "--key-file", backupKey})
	require.Error(t, err, "unknown keyring backup format must fail closed")

	missing := filepath.Join(t.TempDir(), "missing")
	require.NoError(t, credentialcrypto.InitializeLocalDirectory(missing))
	_, _, err = Dispatch([]string{"new-api", "keyring-check", "--state", missing})
	require.Error(t, err)
}

func TestRecoveryFaultsNeverPublishOrOverwrite(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, "source")
	require.NoError(t, Initialize(state, "test"))
	dbDir, keyDir := filepath.Join(root, "db"), filepath.Join(root, "keys")
	require.NoError(t, credentialcrypto.InitializeLocalDirectory(dbDir))
	require.NoError(t, credentialcrypto.InitializeLocalDirectory(keyDir))
	dbBackup, ringBackup := filepath.Join(dbDir, "backup.sqlite"), filepath.Join(keyDir, "backup.ring")
	require.NoError(t, Backup(state, dbBackup, ringBackup))
	release, err := acquire(state)
	require.NoError(t, err)
	require.Error(t, Check(state))
	require.Error(t, Backup(state, filepath.Join(dbDir, "busy.sqlite"), filepath.Join(keyDir, "busy.ring")))
	release()
	require.NoError(t, Check(state))
	interrupted := filepath.Join(root, "interrupted")
	require.NoError(t, createState(interrupted))
	require.NoError(t, copyNew(dbBackup, filepath.Join(interrupted, databaseName)))
	require.Error(t, Check(interrupted))
	handled, unlock, err := Dispatch([]string{"new-api", "serve", "--state", interrupted})
	require.True(t, handled)
	require.Nil(t, unlock)
	require.Error(t, err)
	require.Error(t, Restore(interrupted, dbBackup, ringBackup))
	// Wrong but structurally valid KEK: bypass only the unkeyed checksum in the
	// TEST manifest, proving the authenticated probe rejects the mismatched ring.
	wrong := filepath.Join(keyDir, "wrong.ring")
	require.NoError(t, credentialcrypto.InitializeLocalFile(wrong))
	manifest, err := readManifest(dbBackup + ".manifest.json")
	require.NoError(t, err)
	wrongHash, err := fileHash(wrong)
	require.NoError(t, err)
	manifest.KeySHA256 = wrongHash
	require.NoError(t, os.Remove(dbBackup+".manifest.json"))
	require.NoError(t, saveManifest(dbBackup+".manifest.json", manifest))
	wrongTarget := filepath.Join(root, "wrong-key")
	require.Error(t, Restore(wrongTarget, dbBackup, wrong))
	_, err = os.Stat(filepath.Join(wrongTarget, readyName))
	require.True(t, os.IsNotExist(err))
	require.NoError(t, Check(state))
	// Missing ring and corrupted database both fail closed.
	require.NoError(t, os.Rename(filepath.Join(state, ringName), filepath.Join(state, "missing.ring")))
	require.Error(t, Check(state))
	require.NoError(t, os.Rename(filepath.Join(state, "missing.ring"), filepath.Join(state, ringName)))
	require.NoError(t, os.WriteFile(dbBackup, []byte("interrupted database copy"), 0600))
	manifest.DatabaseSHA256, err = fileHash(dbBackup)
	require.NoError(t, err)
	manifest.KeySHA256, err = fileHash(ringBackup)
	require.NoError(t, err)
	require.NoError(t, os.Remove(dbBackup+".manifest.json"))
	require.NoError(t, saveManifest(dbBackup+".manifest.json", manifest))
	corruptTarget := filepath.Join(root, "corrupt")
	require.Error(t, Restore(corruptTarget, dbBackup, ringBackup))
	_, err = os.Stat(filepath.Join(corruptTarget, readyName))
	require.True(t, os.IsNotExist(err))
	require.NoError(t, Check(state))
}

func TestStateLockReleasedAfterProcessDeath(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	require.NoError(t, Initialize(state, "test"))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestStateLockChild$")
	cmd.Env = append(os.Environ(), "SUANJIE_LOCK_TEST_CHILD="+state)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	defer func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	}()
	ready := make(chan string, 1)
	go func() { line, _ := bufio.NewReader(stdout).ReadString('\n'); ready <- line }()
	select {
	case line := <-ready:
		require.Equal(t, "locked\n", line)
	case <-ctx.Done():
		t.Fatal("child lock barrier timed out")
	}
	_, err = acquire(state)
	require.Error(t, err)
	require.NoError(t, cmd.Process.Kill())
	require.Error(t, cmd.Wait())
	require.NoError(t, Check(state), "OS lock must release without deleting a stale sentinel")
}

func TestStateLockChild(t *testing.T) {
	state := os.Getenv("SUANJIE_LOCK_TEST_CHILD")
	if state == "" {
		t.Skip("subprocess helper")
	}
	release, err := acquire(state)
	require.NoError(t, err)
	defer release()
	fmt.Println("locked")
	select {}
}

func TestColdChannelMigration(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "source")
	require.NoError(t, Initialize(source, "test"))
	db, closeDB, err := openDatabase(filepath.Join(source, databaseName))
	require.NoError(t, err)
	ch := model.Channel{Type: constant.ChannelTypeOpenAI, Key: "synthetic-cold-one\nsynthetic-cold-two", Name: "synthetic-cold", Status: common.ChannelStatusManuallyDisabled, ChannelInfo: model.ChannelInfo{IsMultiKey: true, MultiKeySize: 2}}
	require.NoError(t, db.Create(&ch).Error)
	closeDB()
	for round := range 2 {
		dbDir, keyDir := filepath.Join(root, fmt.Sprintf("database-%d", round)), filepath.Join(root, fmt.Sprintf("keys-%d", round))
		require.NoError(t, credentialcrypto.InitializeLocalDirectory(dbDir))
		require.NoError(t, credentialcrypto.InitializeLocalDirectory(keyDir))
		databaseBackup, keyBackup := filepath.Join(dbDir, "snapshot.db"), filepath.Join(keyDir, "ring")
		restoreCheck := filepath.Join(root, fmt.Sprintf("restore-%d", round))
		release, err := acquire(source)
		require.NoError(t, err)
		require.Error(t, MigrateChannel(source, ch.Id, databaseBackup, keyBackup, restoreCheck), "running state is never migrated or copied")
		release()
		require.NoError(t, MigrateChannel(source, ch.Id, databaseBackup, keyBackup, restoreCheck))
		require.NoError(t, Check(source))
		require.NoError(t, Check(restoreCheck))
		db, closeDB, err := openDatabase(filepath.Join(source, databaseName))
		require.NoError(t, err)
		var migrated model.Channel
		require.NoError(t, db.First(&migrated, ch.Id).Error)
		require.Empty(t, migrated.Key)
		require.NotEmpty(t, migrated.CredentialRef)
		require.Equal(t, common.ChannelStatusManuallyDisabled, migrated.Status)
		var count int64
		require.NoError(t, db.Model(&credentials.Head{}).Count(&count).Error)
		require.EqualValues(t, 1, count, "repeated migration does not duplicate credentials")
		p, err := credentialcrypto.NewLocalFileKeyProvider(filepath.Join(source, ringName))
		require.NoError(t, err)
		store := &credentials.Store{DB: db, Environment: "test", ProviderID: "local-test", Provider: p}
		r := &credentials.Resolver{Environment: "test", Repository: store, Providers: map[string]credentialcrypto.KeyProvider{"local-test": p}, Audit: store}
		require.NoError(t, r.WithCredential(context.Background(), credentials.Principal{TenantID: "default", UserID: "synthetic-check", PlatformOperator: true}, migrated.CredentialRef, 1, "relay", func(secret []byte) error { require.Equal(t, ch.Key, string(secret)); return nil }))
		closeDB()
	}
}

func TestTOTPColdMigrationAndRecovery(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "legacy")
	require.NoError(t, Initialize(source, "test"))
	db, closeDB, err := openDatabase(filepath.Join(source, databaseName))
	require.NoError(t, err)
	seed := "JBSWY3DPEHPK3PXP"
	rows := []model.TwoFA{{Id: 11, UserId: 11, Secret: seed, IsEnabled: true, FailedAttempts: 3}, {Id: 12, UserId: 12, Secret: seed}}
	require.NoError(t, db.Session(&gorm.Session{SkipHooks: true}).Create(&rows).Error)
	require.NoError(t, db.Migrator().DropTable(&model.TOTPStorageState{}))
	closeDB()
	m, err := readManifest(filepath.Join(source, readyName))
	require.NoError(t, err)
	m.TOTP = false
	require.NoError(t, os.Remove(filepath.Join(source, readyName)))
	require.NoError(t, saveManifest(filepath.Join(source, readyName), m))
	require.NoError(t, os.RemoveAll(filepath.Join(source, "totp-keys")))
	dbDir, keyDir := filepath.Join(root, "db-backups"), filepath.Join(root, "key-backups")
	require.NoError(t, credentialcrypto.InitializeLocalDirectory(dbDir))
	require.NoError(t, credentialcrypto.InitializeLocalDirectory(keyDir))
	target := filepath.Join(root, "migrated")
	require.NoError(t, MigrateTOTPState(source, filepath.Join(dbDir, "before.sqlite"), filepath.Join(keyDir, "before.ring"), target))
	require.NoError(t, Check(target))
	migrated, closeMigrated, err := openDatabase(filepath.Join(target, databaseName))
	require.NoError(t, err)
	codec, _, err := totpops.OpenKeys(filepath.Join(target, "totp-keys"))
	require.NoError(t, err)
	require.NoError(t, model.TOTPReady(migrated, codec))
	var stored model.TwoFA
	require.NoError(t, migrated.First(&stored, 11).Error)
	require.Equal(t, 3, stored.FailedAttempts)
	require.True(t, stored.IsEnabled)
	require.False(t, strings.Contains(stored.Secret, seed), "stored seed is not encrypted")
	plain, err := codec.Open(context.Background(), stored)
	require.NoError(t, err)
	require.True(t, string(plain) == seed)
	clear(plain)
	closeMigrated()
	original, closeOriginal, err := openDatabase(filepath.Join(source, databaseName))
	require.NoError(t, err)
	var old model.TwoFA
	require.NoError(t, original.First(&old, 11).Error)
	require.Zero(t, old.SecretFormat)
	require.True(t, old.Secret == seed)
	closeOriginal()
	dbBackup, keyBackup := filepath.Join(dbDir, "encrypted.sqlite"), filepath.Join(keyDir, "encrypted.ring")
	require.NoError(t, Backup(target, dbBackup, keyBackup))
	restored := filepath.Join(root, "restored")
	require.NoError(t, Restore(restored, dbBackup, keyBackup))
	require.NoError(t, Check(restored))
	restoredCodec, _, err := totpops.OpenKeys(filepath.Join(restored, "totp-keys"))
	require.NoError(t, err)
	oldKey, err := codec.Provider.GetKeyVersion(context.Background())
	require.NoError(t, err)
	newKey, err := restoredCodec.Provider.GetKeyVersion(context.Background())
	require.NoError(t, err)
	require.NotEqual(t, oldKey, newKey)
	// Same-host duplicate instance and cold operations cannot share live keys.
	release, err := totpops.Acquire(filepath.Join(restored, "totp-keys"))
	require.NoError(t, err)
	_, err = totpops.Acquire(filepath.Join(restored, "totp-keys"))
	require.Error(t, err)
	require.Error(t, totpops.Rotate(filepath.Join(restored, databaseName), filepath.Join(restored, "totp-keys")))
	release()
	require.NoError(t, totpops.Rotate(filepath.Join(restored, databaseName), filepath.Join(restored, "totp-keys")))
	require.NoError(t, Check(restored))
	// Losing a ring never creates a replacement or publishes a successful check.
	ring := filepath.Join(restored, "totp-keys", "totp.ring")
	require.NoError(t, os.Rename(ring, ring+".held"))
	require.Error(t, Check(restored))
	_, _, err = totpops.OpenKeys(filepath.Join(restored, "totp-keys"))
	require.Error(t, err)
	require.NoError(t, os.Rename(ring+".held", ring))
	require.NoError(t, Check(restored))
}
