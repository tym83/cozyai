package audit

import (
	"context"
	"errors"
	"fmt"

	"github.com/minio/minio-go/v7"
)

// ObjectLockReader is the read-only S3 retention policy interface.
type ObjectLockReader interface {
	GetObjectLockConfig(context.Context, string) (string, *minio.RetentionMode, *uint, *minio.ValidityUnit, error)
}

// CheckRetention verifies the actual sink policy. It cannot prove retention
// of older objects or detect an explicit shorter retention on individual PUTs.
func CheckRetention(ctx context.Context, c ObjectLockReader, bucket string, years uint) error {
	if years < 5 {
		return errors.New("audit retention must be at least five years")
	}
	enabled, mode, n, unit, err := c.GetObjectLockConfig(ctx, bucket)
	if err != nil {
		return fmt.Errorf("read audit bucket retention: %w", err)
	}
	if enabled != "Enabled" || mode == nil || *mode != minio.Compliance || n == nil || unit == nil {
		return errors.New("audit bucket requires enabled COMPLIANCE Object Lock")
	}
	if (*unit == minio.Years && *n >= years) || (*unit == minio.Days && uint64(*n)/366 >= uint64(years)) {
		return nil
	}
	return fmt.Errorf("audit bucket retention is shorter than %d years", years)
}
