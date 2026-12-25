package backup

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/secret"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

// RestoreOffline is a local recovery operation authorized by control of the
// stopped panel's volume. It uses exactly the lock that app.Run acquires.
// It does not open the damaged database for writing or depend on app startup.
func RestoreOffline(ctx context.Context, dir, archive string, passphraseInput io.Reader) error {
	unlock, err := offlineLock(dir)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := os.Lstat(filepath.Join(dir, pendingDir)); !errors.Is(err, os.ErrNotExist) {
		return errors.New("已有待恢复日志，请先启动面板完成恢复")
	}
	passphrase, err := io.ReadAll(io.LimitReader(passphraseInput, maxCredentialBytes+1))
	if err != nil {
		return errors.New("无法读取备份口令")
	}
	defer clear(passphrase)
	if len(passphrase) > maxCredentialBytes {
		return errors.New("备份口令过长")
	}
	passphrase = bytes.TrimSuffix(bytes.TrimSuffix(passphrase, []byte("\n")), []byte("\r"))
	st, err := os.Lstat(archive)
	if err != nil || !st.Mode().IsRegular() {
		return errors.New("备份归档必须是常规文件")
	}
	if st.Size() > maxLocalDBLen+(1<<32) {
		return errTooLarge
	}
	if err := requireSpace(dir, 2*st.Size()); err != nil {
		return errors.New(failureCode(err))
	}
	in, err := os.Open(archive)
	if err != nil {
		return errors.New("无法读取备份归档")
	}
	defer in.Close()
	stage, err := os.MkdirTemp(dir, stagePrefix)
	if err != nil {
		return errors.New(failureCode(err))
	}
	defer os.RemoveAll(stage)
	path := filepath.Join(stage, dbName)
	out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return errors.New(failureCode(err))
	}
	localKey, err := secret.LoadOrCreateKey(filepath.Join(dir, keyName), false)
	if err != nil && !errors.Is(err, secret.ErrKeyMissing) {
		out.Close()
		return errKey
	}
	defer clear(localKey)
	key, _, err := decodeBound(cancelReader{ctx, in}, out, passphrase, localKey, maxLocalDBLen)
	defer clear(key)
	if err := errors.Join(err, out.Close()); err != nil {
		return err
	}
	if err := writeKey(filepath.Join(stage, keyName), key); err != nil {
		return errors.New(failureCode(err))
	}
	candidate, err := prepareDB(ctx, path, nil)
	if err != nil {
		return errInvalidBackup
	}
	defer candidate.Close()
	// The old database may be partially migrated or damaged. Preserve its
	// security history if readable, but never require an unusable DB to boot in
	// order to recover the earlier archive. The original pair/WAL are retained.
	var live *store.DB
	oldPath := filepath.Join(dir, dbName)
	_, oldErr := os.Lstat(oldPath)
	hadOld := oldErr == nil
	if oldErr != nil && !errors.Is(oldErr, os.ErrNotExist) {
		return errors.New(failureCode(oldErr))
	}
	if hadOld {
		dsn := (&url.URL{Scheme: "file", Opaque: url.PathEscape(oldPath), RawQuery: "mode=ro&_pragma=trusted_schema(OFF)&_pragma=busy_timeout(1000)"}).String()
		if db, err := sql.Open("sqlite", dsn); err == nil {
			live = &store.DB{DB: db}
			defer db.Close()
		}
	}
	now := time.Now()
	hooks := []RestoreHook{preserveSecurityAndSchedule(live, now)}
	if hadOld && live == nil {
		hooks = append(hooks, revokeUnknownOffline(now))
	}
	if err := invalidateRestoreState(ctx, candidate, store.Millis(now), hooks...); err != nil {
		if ctx.Err() != nil || live == nil {
			return errors.New(failureCode(err))
		}
		// The live file could not supply its security history. Fail closed for
		// device credentials rather than reactivating a possibly revoked secret.
		if err := invalidateRestoreState(ctx, candidate, store.Millis(now), preserveSecurityAndSchedule(nil, now), revokeUnknownOffline(now)); err != nil {
			return errors.New(failureCode(err))
		}
	}
	if live != nil {
		if err := live.Close(); err != nil {
			return errors.New(failureCode(err))
		}
	}
	if err := candidate.Close(); err != nil {
		return errors.New(failureCode(err))
	}
	f, err := os.Open(path)
	if err != nil {
		return errors.New(failureCode(err))
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return errors.New(failureCode(err))
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := publishRestore(dir, stage, nil); err != nil {
		return errors.New(failureCode(err))
	}
	if err := ApplyPending(dir); err != nil {
		return errors.New("恢复已提交；请保留数据目录并重新启动以完成重放")
	}
	return nil
}

func revokeUnknownOffline(now time.Time) RestoreHook {
	return func(ctx context.Context, q store.Querier) error {
		_, err := q.ExecContext(ctx, `UPDATE node_credentials SET status='revoked',revoked_at=? WHERE status='active'`, store.Millis(now))
		return err
	}
}
