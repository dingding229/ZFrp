//go:build unix && !linux

package frplog

import "os"

func birthTag(*os.File) string { return "" }
