package backup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/secret"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

const reserveSpace int64 = 64 << 20

func requireSpace(dir string, need int64) error {
	n, err := diskAvailable(dir)
	if err != nil {
		return err
	}
	if n < reserveSpace || need > n-reserveSpace {
		return errSpace
	}
	return nil
}

type receipt struct {
	Trigger        string `json:"trigger"`
	Version        string `json:"version"`
	Schema         int    `json:"schema"`
	Size           int64  `json:"size"`
	SHA256         string `json:"sha256"`
	ModifiedNS     int64  `json:"modified_ns,omitempty"`
	SnapshotSHA256 string `json:"snapshot_sha256,omitempty"`
}

func receiptName(name string) string { return name + ".receipt" }

func writeReceipt(stage, dir, name string, r receipt) error {
	f, err := os.OpenFile(filepath.Join(stage, "receipt"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	err = json.NewEncoder(f).Encode(r)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	// Sync the receipt first: if the final archive name survives a crash, the
	// published-byte checksum can be recovered even without the user's password.
	if err := os.Link(f.Name(), filepath.Join(dir, receiptName(name))); err != nil {
		return err
	}
	return syncDir(dir)
}

func readReceipt(dir, name string) receipt {
	path := filepath.Join(dir, receiptName(name))
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() > 4096 || st.Mode().Perm()&0o077 != 0 {
		return receipt{}
	}
	f, err := os.Open(path)
	if err != nil {
		return receipt{}
	}
	defer f.Close()
	var r receipt
	if json.NewDecoder(io.LimitReader(f, 4096)).Decode(&r) != nil {
		return receipt{}
	}
	switch r.Trigger {
	case "manual", "scheduled", "pre_restore", "pre_migration":
	default:
		return receipt{}
	}
	return r
}

func inspectArchive(ctx context.Context, path string, b Backup, r receipt, key []byte) (int64, string, string) {
	st, err := os.Lstat(path)
	if err != nil {
		return 0, "", "archive_missing"
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0o077 != 0 {
		return 0, "", "archive_unavailable"
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, "", "archive_unavailable"
	}
	defer f.Close()
	var header [headerSize]byte
	if _, err := io.ReadFull(f, header[:]); err != nil || string(header[:8]) != magic || header[8] != formatVersion {
		return st.Size(), "", "archive_damaged"
	}
	if b.Status == "succeeded" && r.ModifiedNS != 0 && r.ModifiedNS == st.ModTime().UnixNano() && r.Size == st.Size() && b.Size == st.Size() && b.SHA256 != "" && b.SHA256 == r.SHA256 {
		switch header[9] {
		case passphraseMode:
			return st.Size(), b.SHA256, ""
		case localMode:
			c, err := newCodec(header[:], nil, key)
			if err != nil {
				return st.Size(), "", "local_archive_unavailable"
			}
			buf := make([]byte, 32+maxVersionLen+c.aead.Overhead())
			defer clear(buf)
			meta, err := c.read(f, buf, 32+maxVersionLen)
			if err != nil || len(meta) <= 32 {
				return st.Size(), "", "local_archive_unavailable"
			}
			return st.Size(), b.SHA256, ""
		}
	}
	hash := sha256.New()
	_, _ = hash.Write(header[:])
	body := io.TeeReader(cancelReader{ctx, f}, hash)
	if header[9] == localMode {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return st.Size(), "", "archive_unavailable"
		}
		hash.Reset()
		k, _, err := decodeBound(io.TeeReader(cancelReader{ctx, f}, hash), io.Discard, nil, key, maxLocalDBLen)
		clear(k)
		if err != nil {
			return st.Size(), "", "local_archive_unavailable"
		}
	} else if header[9] == passphraseMode {
		if b.SHA256 == "" && r.SHA256 == "" {
			return st.Size(), "", "archive_needs_passphrase"
		}
		if _, err := io.Copy(io.Discard, body); err != nil {
			return st.Size(), "", "archive_unavailable"
		}
	} else {
		return st.Size(), "", "archive_damaged"
	}
	sum := hex.EncodeToString(hash.Sum(nil))
	if r.SHA256 != "" && (r.Size != st.Size() || r.SHA256 != sum) || b.SHA256 != "" && b.SHA256 != sum {
		return st.Size(), "", "archive_damaged"
	}
	return st.Size(), sum, ""
}

func (m *Module) reconcileArchives(ctx context.Context) error {
	if err := m.ensureDir(); err != nil {
		return err
	}
	entries, err := os.ReadDir(m.Dir)
	if err != nil {
		return err
	}
	key, _ := secret.LoadOrCreateKey(m.KeyPath, false)
	defer clear(key)
	seen := map[string]bool{}
	var skipped error
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := entry.Name()
		if entry.IsDir() && strings.HasPrefix(name, ".backup-stage-") {
			if err := os.RemoveAll(filepath.Join(m.Dir, name)); err != nil {
				skipped = errors.Join(skipped, err)
			}
			continue
		}
		if !validArchiveName(name) {
			continue
		}
		id, _ := strings.CutSuffix(name, ".zfrpbak")
		if !validID(id) {
			digest := sha256.Sum256([]byte("zfrp/imported-archive:" + name))
			id = hex.EncodeToString(digest[:16])
		}
		seen[id] = true
		b, err := readBackup(m.DB.QueryRowContext(ctx, `SELECT `+columns+` FROM backups WHERE file_name=?`, name))
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			skipped = errors.Join(skipped, err)
			continue
		}
		newRow := errors.Is(err, sql.ErrNoRows)
		if !newRow {
			delete(seen, id)
			id = b.ID
			seen[id] = true
		}
		r := readReceipt(m.Dir, name)
		if newRow {
			modtime := time.Now().UTC()
			if info, e := entry.Info(); e == nil {
				modtime = info.ModTime().UTC()
			}
			trigger := r.Trigger
			if trigger == "" {
				trigger = "manual"
			}
			b = Backup{ID: id, FileName: name, Trigger: trigger, Version: r.Version, Schema: r.Schema, Created: modtime}
		}
		// Startup checks all local recipients (a restore may have changed the
		// master key), and verifies uncertain portable files by a durable receipt.
		size, sum, code := inspectArchive(ctx, filepath.Join(m.Dir, name), b, r, key)
		status := "succeeded"
		if code != "" {
			status = "failed"
		}
		if !newRow && b.Status == status && b.Error == code && b.Size == size && (sum == "" || b.SHA256 == sum) {
			continue
		}
		wasRunning := b.Status == "running"
		done := time.Now().UTC()
		b.Status, b.Error, b.Size, b.Finished = status, code, size, &done
		if sum != "" {
			b.SHA256 = sum
		} // retain the expected digest on error
		if err := durableTx(ctx, m.DB.DB, func(tx *sql.Tx) error {
			if newRow {
				_, err := tx.ExecContext(ctx, insertBackup, b.values()...)
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE backups SET status=?, error_message=?,size_bytes=?,sha256=?,finished_at=? WHERE id=?`, b.Status, b.Error, b.Size, b.SHA256, store.Millis(done), b.ID); err != nil {
				return err
			}
			if wasRunning {
				return recordOutcome(ctx, tx, id, status, done)
			}
			return nil
		}); err != nil {
			skipped = errors.Join(skipped, err)
			continue
		}
		if wasRunning {
			m.finished(id, status)
		} else {
			m.changed(id)
		}
	}
	rows, err := m.DB.QueryContext(ctx, `SELECT id,status FROM backups WHERE status IN ('running','succeeded')`)
	if err != nil {
		return err
	}
	type missed struct{ id, status string }
	var missing []missed
	for rows.Next() {
		var record missed
		if err := rows.Scan(&record.id, &record.status); err != nil {
			rows.Close()
			return err
		}
		if !seen[record.id] {
			missing = append(missing, record)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, record := range missing {
		done := time.Now().UTC()
		if err := durableTx(ctx, m.DB.DB, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE backups SET status='failed',error_message=CASE status WHEN 'running' THEN 'interrupted' ELSE 'archive_missing' END,finished_at=? WHERE id=?`, store.Millis(done), record.id); err != nil {
				return err
			}
			if record.status == "running" {
				return recordOutcome(ctx, tx, record.id, "failed", done)
			}
			return nil
		}); err != nil {
			skipped = errors.Join(skipped, err)
			continue
		}
		if record.status == "running" {
			m.finished(record.id, "failed")
		} else {
			m.changed(record.id)
		}
	}
	return errors.Join(skipped, syncDir(m.Dir))
}

// RegisterArchives is safe after migration while the owner holds the data-dir
// lock; the runner also performs it at startup (including restart recovery).
func RegisterArchives(ctx context.Context, db *store.DB, dataDir string) error {
	return startupBackup(db, dataDir).reconcileArchives(ctx)
}

// Reuse only an authenticated archive of exactly the same logical SQLite
// snapshot and migration version. This also works before backups exists.
func (m *Module) findPreMigration(ctx context.Context, schema int, snapshot string, key []byte) (*Backup, error) {
	entries, err := os.ReadDir(m.Dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := entry.Name()
		id, ok := strings.CutSuffix(name, ".zfrpbak")
		if !ok || !validID(id) {
			continue
		}
		r := readReceipt(m.Dir, name)
		if r.Trigger != "pre_migration" || r.Schema != schema || r.SnapshotSHA256 != snapshot {
			continue
		}
		size, digest, code := inspectArchive(ctx, filepath.Join(m.Dir, name), Backup{}, r, key)
		if code != "" || size != r.Size || digest != r.SHA256 {
			continue
		}
		when := time.Unix(0, r.ModifiedNS).UTC()
		return &Backup{ID: id, FileName: name, Trigger: r.Trigger, Status: "succeeded", Version: r.Version, Size: size, SHA256: digest, Schema: schema, Created: when, Finished: &when}, nil
	}
	return nil, nil
}
