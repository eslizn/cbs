package driver

import (
	"context"
	"fmt"

	"github.com/eslizn/cbs/cloud/backend"
	fsbk "github.com/eslizn/cbs/cloud/backend/fs"
	s3bk "github.com/eslizn/cbs/cloud/backend/s3"
	"github.com/eslizn/cbs/cloud/cleanup"
)

// CleanupOptions tunes a Cleanup pass.
type CleanupOptions = cleanup.Options

// CleanupStats summarises a Cleanup pass.
type CleanupStats = cleanup.Stats

// ErrCleanupRunning surfaces from Cleanup when cleanup-lock.bcv shows a
// non-expired marker held by another runner.
var ErrCleanupRunning = cleanup.ErrCleanupRunning

// Cleanup runs the garbage-collection protocol against the container
// addressed by dsn. The DSN must use the s3:// scheme (CBS container);
// mode= is ignored because cleanup writes the manifest regardless of
// the caller's read/write intent.
//
// Returns ErrCleanupRunning if another cleanup is active.
func Cleanup(ctx context.Context, dsn string, opts CleanupOptions) (*CleanupStats, error) {
	d, err := ParseDSN(dsn)
	if err != nil {
		return nil, err
	}
	if !d.IsCBS {
		return nil, fmt.Errorf("%w: cleanup requires an s3:// DSN (CBS container)", ErrInvalidDSN)
	}
	bk, err := backendForDSN(ctx, d)
	if err != nil {
		return nil, err
	}
	return cleanup.Run(ctx, bk, opts)
}

// backendForDSN constructs the backend.Backend implied by the DSN fields
// (Bucket for S3, Path for FS). Shared with the open path so both surfaces
// consume the same configuration.
func backendForDSN(ctx context.Context, d *DSN) (backend.Backend, error) {
	if d.Bucket != "" {
		return s3bk.New(ctx, s3bk.Config{
			Region:          d.Region,
			Bucket:          d.Bucket,
			Endpoint:        d.Endpoint,
			UsePathStyle:    d.UsePathStyle,
			KeyPrefix:       d.KeyPrefix,
			AWSAccessKeyID:  d.AWSAccessKeyID,
			AWSSecretKey:    d.AWSSecretKey,
			AWSSessionToken: d.AWSSessionToken,
		})
	}
	return fsbk.New(d.Path)
}
