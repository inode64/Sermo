package checks

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"sermo/internal/hostfs"
)

const (
	nfsdVersions    = "/proc/fs/nfsd/versions"
	maxNFSdVersions = 4096
)

type nfsdCheck struct {
	base
	read func(string, int64) ([]byte, error)
}

func newNFSdCheck(b base) nfsdCheck {
	return nfsdCheck{base: b, read: hostfs.ReadRegularFile}
}

func (c nfsdCheck) Run(ctx context.Context) Result {
	start := time.Now()
	if ctx.Err() != nil {
		return c.unavailableResult(ctx.Err().Error(), start)
	}
	data, err := c.read(nfsdVersions, maxNFSdVersions+1)
	if err != nil {
		return c.unavailableResult(fmt.Sprintf("read %s: %v", nfsdVersions, err), start)
	}
	versions := strings.Fields(string(data))
	if len(versions) == 0 || len(data) > maxNFSdVersions || ctx.Err() != nil {
		return c.unavailableResult("incomplete nfsd version list", start)
	}
	enabled := slices.Contains(versions, "+3")
	if enabled && slices.Contains(versions, "-3") {
		return c.unavailableResult("contradictory nfsd version list", start)
	}
	message := "nfsd does not serve NFSv3"
	if enabled {
		message = "nfsd serves NFSv3"
	}
	res := c.result(enabled, message, start)
	res.Data = map[string]any{DataKeyPath: nfsdVersions}
	return res
}
