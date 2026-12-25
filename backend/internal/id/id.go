// Package id 生成带前缀、按时间排序的唯一 ID，例如 tun_01jabc...。
package id

import (
	"crypto/rand"
	"encoding/base32"
	"encoding/binary"
	"time"
)

// 各类对象的前缀。
const (
	Session    = "ses"
	Audit      = "aud"
	Node       = "nod"
	Credential = "crd"
	Enrollment = "enr"
	Command    = "cmd"
	Event      = "evt"
	Instance   = "ins"
	Tunnel     = "tun"
	Visitor    = "vis"
	Channel    = "chn"
	Rule       = "rul"
	Alert      = "alt"
	Delivery   = "dlv"
	Backup     = "bak"
	Job        = "job"
)

var enc = base32.NewEncoding("0123456789abcdefghjkmnpqrstvwxyz").WithPadding(base32.NoPadding)

// New 返回 prefix_ 加 26 个字符：48 位毫秒时间戳与 80 位随机数。
func New(prefix string) string {
	var b [16]byte
	var ts [8]byte
	binary.BigEndian.PutUint64(ts[:], uint64(time.Now().UnixMilli()))
	copy(b[:6], ts[2:])
	rand.Read(b[6:]) // crypto/rand.Read 不会返回错误
	return prefix + "_" + enc.EncodeToString(b[:])
}
