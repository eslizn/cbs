package driver

import (
	"context"
	"fmt"

	"github.com/eslizn/cbs/cloud/backend"
	azurebk "github.com/eslizn/cbs/cloud/backend/azure"
	fsbk "github.com/eslizn/cbs/cloud/backend/fs"
	gcsbk "github.com/eslizn/cbs/cloud/backend/gcs"
	s3bk "github.com/eslizn/cbs/cloud/backend/s3"
	tcbbk "github.com/eslizn/cbs/cloud/backend/tcb"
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
// addressed by dsn. The DSN must address a CBS container (s3://, tcb://,
// gcs://, or azure://); mode= is ignored because cleanup writes the
// manifest regardless of the caller's read/write intent.
//
// Returns ErrCleanupRunning if another cleanup is active.
func Cleanup(ctx context.Context, dsn string, opts CleanupOptions) (*CleanupStats, error) {
	d, err := ParseDSN(dsn)
	if err != nil {
		return nil, err
	}
	if !d.IsCBS {
		return nil, fmt.Errorf("%w: cleanup requires a CBS DSN", ErrInvalidDSN)
	}
	bk, err := backendForDSN(ctx, d)
	if err != nil {
		return nil, err
	}
	return cleanup.Run(ctx, bk, opts)
}

// backendForDSN constructs the backend.Backend implied by the DSN fields
// (CloudBase, GCS, Azure, S3, or FS). Shared with the open path so both
// surfaces consume the same configuration.
func backendForDSN(ctx context.Context, d *DSN) (backend.Backend, error) {
	if d.CloudBaseBucketID != "" {
		return tcbbk.New(tcbbk.Config{
			EnvID: d.CloudBaseEnvID, BucketID: d.CloudBaseBucketID,
			AccessToken: d.CloudBaseAccessToken, SecretID: d.CloudBaseSecretID,
			SecretKey: d.CloudBaseSecretKey, Endpoint: d.CloudBaseEndpoint,
			KeyPrefix: d.KeyPrefix,
		})
	}
	if d.GCSBucket != "" {
		return gcsbk.New(gcsbk.Config{Bucket: d.GCSBucket, KeyPrefix: d.KeyPrefix, AuthMethod: gcsbk.AccessTokenAuth{Token: d.GCSAccessToken}})
	}
	if d.AzureContainer != "" {
		return azurebk.New(azurebk.Config{AccountName: d.AzureAccountName, AccountKey: d.AzureAccountKey, Container: d.AzureContainer, KeyPrefix: d.KeyPrefix})
	}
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
