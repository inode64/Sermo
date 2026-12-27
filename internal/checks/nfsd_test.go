package checks

import (
	"os"
	"strings"
	"testing"
)

func TestNFSdRequiresTheExactVersion(t *testing.T) {
	for _, test := range []struct {
		text             string
		err              error
		enabled, unknown bool
	}{
		{"-2 +3 +4 +4.1\n", nil, true, false},
		{"-3 +4", nil, false, false},
		{"+30 +3.1", nil, false, false},
		{"+3 -3", nil, false, true},
		{"", nil, false, true},
		{"+3", os.ErrPermission, false, true},
		{"+3" + strings.Repeat(" ", maxNFSdVersions), nil, false, true},
	} {
		check := newNFSdCheck(base{})
		check.read = func(path string, limit int64) ([]byte, error) {
			if path != nfsdVersions || limit != maxNFSdVersions+1 {
				t.Fatalf("unexpected read %q (%d)", path, limit)
			}
			return []byte(test.text), test.err
		}
		got := check.Run(t.Context())
		if got.OK != test.enabled || got.Unavailable != test.unknown {
			t.Errorf("%q: %+v", strings.TrimSpace(test.text), got)
		}
	}
}
