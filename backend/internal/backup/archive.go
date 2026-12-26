package backup

import (
	"context"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"os"

	"crypto/sha256"
	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/hkdf"
)

// V1: magic, format version, key mode, random salt and nonce prefix, then
// length-prefixed AEAD records. Every record authenticates the whole header,
// frame length and ordinal. An authenticated empty record is mandatory at EOF.
// The first record contains the raw master key and producer version. The rest
// are raw SQLite bytes, not an archive of user-selected paths or compressed data.
const (
	magic          = "ZFRPBAK\x00"
	formatVersion  = 1
	passphraseMode = 1
	localMode      = 2
	headerSize     = 8 + 2 + 16 + 16
	chunkSize      = 256 << 10
	maxVersionLen  = 128
	// Leave space for framing, metadata and the HTTP multipart envelope.
	maxDBLen = maxBackupLen - (1 << 20)
)

var errInvalidBackup = errors.New("invalid backup")

type frameCodec struct {
	aead    cipher.AEAD
	aad     [headerSize + 8 + 4]byte
	nonce   [chacha20poly1305.NonceSizeX]byte
	ordinal uint64
}

func newCodec(header, passphrase, master []byte) (*frameCodec, error) {
	if string(header[:8]) != magic || header[8] != formatVersion {
		return nil, errInvalidBackup
	}
	var key []byte
	switch header[9] {
	case passphraseMode:
		if len(passphrase) == 0 {
			return nil, errInvalidBackup
		}
		key = argon2.IDKey(passphrase, header[10:26], 3, 64*1024, 1, 32)
	case localMode:
		if len(master) != 32 || len(passphrase) != 0 {
			return nil, errInvalidBackup
		}
		key = make([]byte, 32)
		if _, err := io.ReadFull(hkdf.New(sha256.New, master, header[10:26], []byte("zfrp/local-backup/v1")), key); err != nil {
			return nil, err
		}
	default:
		return nil, errInvalidBackup
	}
	defer clear(key)
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, err
	}
	c := &frameCodec{aead: aead}
	copy(c.aad[:], header)
	copy(c.nonce[:16], header[26:])
	return c, nil
}

func (c *frameCodec) frame(size uint32) {
	binary.BigEndian.PutUint64(c.nonce[16:], c.ordinal)
	binary.BigEndian.PutUint64(c.aad[headerSize:], c.ordinal)
	binary.BigEndian.PutUint32(c.aad[headerSize+8:], size)
	c.ordinal++
}

func (c *frameCodec) write(w io.Writer, plain []byte) error {
	c.frame(uint32(len(plain)))
	if _, err := w.Write(c.aad[headerSize+8:]); err != nil {
		return err
	}
	_, err := w.Write(c.aead.Seal(nil, c.nonce[:], plain, c.aad[:]))
	return err
}

func (c *frameCodec) read(r io.Reader, buf []byte, max uint32) ([]byte, error) {
	var size [4]byte
	if _, err := io.ReadFull(r, size[:]); err != nil {
		return nil, errInvalidBackup
	}
	n := binary.BigEndian.Uint32(size[:])
	if n > max {
		return nil, errInvalidBackup
	}
	c.frame(n)
	buf = buf[:int(n)+c.aead.Overhead()]
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, errInvalidBackup
	}
	out, err := c.aead.Open(buf[:0], c.nonce[:], buf, c.aad[:])
	if err != nil {
		return nil, errInvalidBackup
	}
	return out, nil
}

const maxLocalDBLen int64 = 1 << 44 // SQLite plus filesystem free-space limits apply offline.

type cancelReader struct {
	ctx context.Context
	r   io.Reader
}

func (r cancelReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

type cancelWriter struct {
	ctx context.Context
	w   io.Writer
}

func (w cancelWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	return w.w.Write(p)
}

func encode(w io.Writer, db *os.File, dbKey, passphrase, localKey []byte, version string) error {
	if len(dbKey) != 32 || len(version) == 0 || len(version) > maxVersionLen {
		return errInvalidBackup
	}
	st, err := db.Stat()
	if err != nil {
		return err
	}
	limit := int64(maxDBLen)
	if localKey != nil {
		limit = maxLocalDBLen
	}
	if st.Size() <= 0 || st.Size() > limit {
		return errTooLarge
	}
	var header [headerSize]byte
	copy(header[:], magic)
	header[8], header[9] = formatVersion, passphraseMode
	if localKey != nil {
		header[9] = localMode
	}
	if _, err := rand.Read(header[10:]); err != nil {
		return err
	}
	c, err := newCodec(header[:], passphrase, localKey)
	if err != nil {
		return err
	}
	if _, err = w.Write(header[:]); err != nil {
		return err
	}
	meta := append(append(make([]byte, 0, 32+len(version)), dbKey...), version...)
	defer clear(meta)
	if err = c.write(w, meta); err != nil {
		return err
	}
	buf := make([]byte, chunkSize)
	defer clear(buf)
	for {
		n, err := io.ReadFull(db, buf)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return err
		}
		if n > 0 {
			if err := c.write(w, buf[:n]); err != nil {
				return err
			}
		}
		if err != nil {
			return c.write(w, nil)
		}
	}
}

func decode(r io.Reader, db io.Writer, passphrase, localKey []byte) ([]byte, string, error) {
	return decodeBound(r, db, passphrase, localKey, maxDBLen)
}
func decodeBound(r io.Reader, db io.Writer, passphrase, localKey []byte, maxBytes int64) ([]byte, string, error) {
	var header [headerSize]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, "", errInvalidBackup
	}
	c, err := newCodec(header[:], passphrase, localKey)
	if err != nil {
		return nil, "", err
	}
	buf := make([]byte, chunkSize+c.aead.Overhead())
	defer clear(buf)
	meta, err := c.read(r, buf, 32+maxVersionLen)
	if err != nil || len(meta) <= 32 {
		return nil, "", errInvalidBackup
	}
	key := append([]byte(nil), meta[:32]...)
	version := string(meta[32:])
	var length int64
	lastShort := false
	for {
		plain, err := c.read(r, buf, chunkSize)
		if err != nil {
			clear(key)
			return nil, "", err
		}
		if len(plain) == 0 {
			var extra [1]byte
			if _, err := io.ReadFull(r, extra[:]); err != io.EOF || length == 0 {
				clear(key)
				return nil, "", errInvalidBackup
			}
			return key, version, nil
		}
		length += int64(len(plain))
		if lastShort || length > maxBytes {
			clear(key)
			return nil, "", errInvalidBackup
		}
		lastShort = len(plain) < chunkSize
		if _, err = db.Write(plain); err != nil {
			clear(key)
			return nil, "", err
		}
	}
}
