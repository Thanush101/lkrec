//go:build !s3

package main

// upload_none.go: default build without the AWS SDK; recordings stay in output_dir.

import "errors"

func s3Enabled() bool { return false }

func initS3() error {
	if cfg.S3.Bucket != "" {
		return errors.New("s3.bucket is set but this binary was built without S3 support (go build -tags s3)")
	}
	return nil
}

func upload(string, string) error { return errors.New("built without S3 support") }
