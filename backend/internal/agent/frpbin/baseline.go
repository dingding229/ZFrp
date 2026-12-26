package frpbin

import (
	"fmt"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

const (
	baselineVersion = "0.72.1"
	releaseURL      = "https://github.com/fatedier/frp/releases/download"
)

// 取自官方 v0.72.1 的 frp_sha256_checksums.txt。
var baselineSums = map[string]string{
	"linux_amd64":    "2cd1ea94ad059d457d52a74a5346fa7807ed196187405e834f5547df20ee4394",
	"linux_arm":      "a94b9b2d1fb7e585b02fac06de99c576b54547c3cac0a1494b212fb1f87f17c7",
	"linux_arm64":    "3e871c34999cc25a20078fe3ccd3e58c6bdd339abe7a07320c5431cb08f0ce2d",
	"linux_loong64":  "8eff081278388a32ca9bad1413770fb0a318af7d4eb7377e8e8cc8bac1a74de9",
	"linux_mips":     "69acbaf4d234e0a9878016a29c85437bcf27e09d97f494d96db7a33d04ac0266",
	"linux_mips64":   "c80101f8ac0a7956b6d6083d64d00faa28b8b4f0b5ba382a03ef77e7eb6009fc",
	"linux_mips64le": "b42c6a377c036a1c39ca342556df710cd927b7f4882ea7013f5d8126437bbe9f",
	"linux_mipsle":   "9633b3d3ba19b3af62315d722ffbd27d0b8284e6fc83c7c5b19676784379d716",
	"linux_riscv64":  "d6c742973095e28888fa7b3cf6090e1df7cfa8072fe836e84531133bf4ca1b22",
}

// Baseline 返回基准版本的官方下载地址与校验值。版本管理（O4）完成前，面板用它下发 frp。
func Baseline(version, os, arch string) (protocol.Asset, bool) {
	sum, ok := baselineSums[os+"_"+arch]
	if !ok || version != baselineVersion {
		return protocol.Asset{}, false
	}
	name := fmt.Sprintf("frp_%s_%s_%s.tar.gz", version, os, arch)
	return protocol.Asset{
		Version: version, FileName: name, SHA256: sum,
		URL: fmt.Sprintf("%s/v%s/%s", releaseURL, version, name),
	}, true
}
