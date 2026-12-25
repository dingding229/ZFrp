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
	Trigger string `json:"trigger"`
	Version string `json:"version"`
	Schema  int    `json:"schema"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256"`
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
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := entry.Name()
		if entry.IsDir() && strings.HasPrefix(name, ".backup-stage-") {
			if err := os.RemoveAll(filepath.Join(m.Dir, name)); err != nil {
				return err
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
			return err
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
		if !newRow && b.Status == status && b.Error == code && b.Size == size && b.SHA256 == sum {
			continue
		}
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
			_, err := tx.ExecContext(ctx, `UPDATE backups SET status=?, error_message=?,size_bytes=?,sha256=?,finished_at=? WHERE id=?`, b.Status, b.Error, b.Size, b.SHA256, store.Millis(done), b.ID)
			return err
		}); err != nil {
			return err
		}
		m.finished(id, status)
	}
	rows, err := m.DB.QueryContext(ctx, `SELECT id FROM backups WHERE status IN ('running','succeeded')`)
	if err != nil {
		return err
	}
	var missing []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		if !seen[id] {
			missing = append(missing, id)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, id := range missing {
		if err := durableTx(ctx, m.DB.DB, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE backups SET status='failed',error_message=CASE status WHEN 'running' THEN 'interrupted' ELSE 'archive_missing' END,finished_at=? WHERE id=?`, store.Millis(time.Now()), id)
			return err
		}); err != nil {
			return err
		}
		m.finished(id, "failed")
	}
	return syncDir(m.Dir)
}

// RegisterArchives is safe after migration while the owner holds the data-dir
// lock; the runner also performs it at startup (including restart recovery).
func RegisterArchives(ctx context.Context, db *store.DB, dataDir string) error {
	return startupBackup(db, dataDir).reconcileArchives(ctx)
}
