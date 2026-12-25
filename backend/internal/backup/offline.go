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

	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/secret"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

// RestoreOffline is a local recovery operation authorized by control of the
// stopped panel's volume. It uses exactly the lock that app.Run acquires.
// It does not open the damaged database for writing or depend on app startup.
func RestoreOffline(ctx context.Context, dir, archive string, passphraseInput io.Reader, restoreHooks ...RestoreHook) error {
	if len(restoreHooks) == 0 {
		return errOfflineHooks
	}
	for _, hook := range restoreHooks {
		if hook == nil {
			return errOfflineHooks
		}
	}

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
		return offlineReason(errTooLarge)
	}
	if err := requireSpace(dir, 2*st.Size()); err != nil {
		return offlineReason(err)
	}
	in, err := os.Open(archive)
	if err != nil {
		return errors.New("无法读取备份归档")
	}
	defer in.Close()
	stage, err := os.MkdirTemp(dir, stagePrefix)
	if err != nil {
		return offlineReason(err)
	}
	defer os.RemoveAll(stage)
	path := filepath.Join(stage, dbName)
	out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return offlineReason(err)
	}
	var header [headerSize]byte
	if _, err := io.ReadFull(in, header[:]); err != nil {
		out.Close()
		return offlineReason(errInvalidBackup)
	}
	if _, err := in.Seek(0, io.SeekStart); err != nil {
		out.Close()
		return offlineReason(err)
	}
	var localKey []byte
	if header[9] == localMode {
		localKey, err = secret.LoadOrCreateKey(filepath.Join(dir, keyName), false)
		if err != nil {
			out.Close()
			return offlineReason(errKey)
		}
	}
	defer clear(localKey)
	key, _, err := decodeBound(cancelReader{ctx, in}, out, passphrase, localKey, maxLocalDBLen)
	defer clear(key)
	if err := errors.Join(err, out.Close()); err != nil {
		return offlineReason(err)
	}
	if err := writeKey(filepath.Join(stage, keyName), key); err != nil {
		return offlineReason(err)
	}
	candidate, err := prepareDB(ctx, path, nil)
	if err != nil {
		if ctx.Err() != nil {
			return offlineReason(ctx.Err())
		}
		return offlineReason(errInvalidBackup)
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
	var securityFailed bool
	preserve := preserveSecurityAndSchedule(live, now)
	hooks := []RestoreHook{func(ctx context.Context, q store.Querier) error {
		err := preserve(ctx, q)
		securityFailed = err != nil
		return err
	}}
	if hadOld && live == nil {
		hooks = append(hooks, revokeUnknownOffline(now))
	}
	auditor := auth.New(auth.Deps{DB: candidate})
	audit := func(ctx context.Context, q store.Querier) error {
		return auditor.Record(ctx, q, auth.AuditEntry{Actor: "system", Action: restoreAction, TargetType: "backup", Detail: map[string]any{"offline": true}})
	}
	hooks = append(hooks, restoreHooks...)
	hooks = append(hooks, audit)
	if err := invalidateRestoreState(ctx, candidate, store.Millis(now), hooks...); err != nil {
		// Only an unreadable live DB permits the fail-closed retry. A module
		// hook failure (or audit failure) must never be retried or skipped.
		if ctx.Err() != nil || live == nil || !securityFailed {
			return offlineReason(err)
		}
		fallback := []RestoreHook{preserveSecurityAndSchedule(nil, now), revokeUnknownOffline(now)}
		fallback = append(fallback, restoreHooks...)
		fallback = append(fallback, audit)
		if err := invalidateRestoreState(ctx, candidate, store.Millis(now), fallback...); err != nil {
			return offlineReason(err)
		}
	}
	if live != nil {
		if err := live.Close(); err != nil {
			return offlineReason(err)
		}
	}
	if err := candidate.Close(); err != nil {
		return offlineReason(err)
	}
	if err := copyRestoreAttributes(path, filepath.Join(dir, dbName), dir, 0o600, false); err != nil {
		return err
	}
	if err := copyRestoreAttributes(filepath.Join(stage, keyName), filepath.Join(dir, keyName), dir, 0o600, true); err != nil {
		return err
	}
	if err := privateRestoreDirectory(stage, dir); err != nil {
		return err
	}
	kf, err := os.Open(filepath.Join(stage, keyName))
	if err != nil {
		return offlineReason(err)
	}
	if err := errors.Join(kf.Sync(), kf.Close()); err != nil {
		return offlineReason(err)
	}
	f, err := os.Open(path)
	if err != nil {
		return offlineReason(err)
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return offlineReason(err)
	}
	if err := ctx.Err(); err != nil {
		return offlineReason(err)
	}
	if err := publishRestore(dir, stage, nil); err != nil {
		return offlineReason(err)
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

var errRestoreOwner = errors.New("无法保留数据文件属主或权限；请使用有权访问该卷的用户执行恢复")
var errOfflineHooks = errors.New("离线恢复未接入实例恢复处理，拒绝执行")

func offlineReason(err error) error {
	if errors.Is(err, errInvalidBackup) {
		return errors.New("备份口令错误、归档损坏或数据库结构不兼容")
	}
	switch failureCode(err) {
	case "insufficient_space":
		return errors.New("磁盘剩余空间不足")
	case "database_too_large":
		return errors.New("本机归档超过离线恢复大小限制")
	case "key_unavailable":
		return errors.New("本机归档需要原主密钥；主密钥不可用")
	case "deadline_exceeded", "interrupted":
		return errors.New("离线恢复已中断")
	default:
		return errors.New("无法完成离线恢复；旧数据未替换")
	}
}
