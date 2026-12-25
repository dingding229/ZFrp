package backup

import (
	"cmp"
	"regexp"
	"strings"
)

var releaseVersion = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)

func digits(s string) bool { return strings.Trim(s, "0123456789") == "" }
func numericCompare(a, b string) int {
	if len(a) != len(b) {
		return cmp.Compare(len(a), len(b))
	}
	return cmp.Compare(a, b)
}

func prerelease(s string) ([]string, bool) {
	if s == "" {
		return nil, true
	}
	p := strings.Split(s, ".")
	for _, id := range p {
		if len(id) > 1 && id[0] == '0' && digits(id) {
			return nil, false
		}
	}
	return p, true
}

func compatibleVersion(saved, current string) bool {
	if saved == "dev" || current == "dev" {
		return saved == current // do not assume an unversioned build is newer
	}
	a := releaseVersion.FindStringSubmatch(saved)
	if a == nil {
		return false
	}
	x, ok := prerelease(a[4])
	if !ok {
		return false
	}
	b := releaseVersion.FindStringSubmatch(current)
	if b == nil {
		return false
	}
	y, ok := prerelease(b[4])
	if !ok {
		return false
	}
	for i := 1; i <= 3; i++ {
		if c := numericCompare(a[i], b[i]); c != 0 {
			return c < 0
		}
	}
	if len(x) == 0 || len(y) == 0 {
		return len(y) == 0
	}
	for i := 0; i < min(len(x), len(y)); i++ {
		l, r := x[i], y[i]
		if l == r {
			continue
		}
		ln, rn := digits(l), digits(r)
		if ln != rn {
			return ln
		}
		if ln {
			return numericCompare(l, r) < 0
		}
		return l < r
	}
	return len(x) <= len(y)
}
