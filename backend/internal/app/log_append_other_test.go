//go:build !linux

package app

import "testing"

func appendLogW3(t *testing.T, _ *child, _, _, _ string) {
	t.Helper()
	t.Skip("safe synthetic frp log writes require Linux /proc fd validation")
}
