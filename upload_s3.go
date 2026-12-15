//go:build s3

package main

// upload_s3.go: optional S3 upload, compiled only with "go build -tags s3" (it adds the AWS SDK, ~+10 MB binary).
// Credentials come from the AWS default chain (AWS_ACCESS_KEY_ID/AWS_SECRET_ACCESS_KEY, shared config, or the
// EC2/ECS instance role), never from lkrec's config.

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

var s3c *s3.Client

func s3Enabled() bool { return s3c != nil }

func initS3() error {
	if cfg.S3.Bucket == "" {
		return nil
	}
	ac, err := config.LoadDefaultConfig(context.Background(), config.WithRegion(cfg.S3.Region))
	if err != nil {
		return err
	}
	s3c = s3.NewFromConfig(ac, func(o *s3.Options) {
		if cfg.S3.Endpoint != "" {
			o.BaseEndpoint = aws.String(cfg.S3.Endpoint)
		}
		o.UsePathStyle = cfg.S3.ForcePathStyle
	})
	return nil
}

// upload tries 3 times with a 60 s timeout each; the object is written with server-side encryption (SSE-S3).
func upload(key, path string) error {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		var f *os.File
		if f, err = os.Open(path); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		_, err = s3c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(cfg.S3.Bucket), Key: aws.String(key), Body: f,
			ContentType: aws.String("audio/ogg"), ServerSideEncryption: "AES256"})
		cancel()
		f.Close()
		if err == nil {
			return nil
		}
		time.Sleep(time.Duration(attempt+1) * 500 * time.Millisecond)
	}
	return fmt.Errorf("s3 upload %s: %w", key, err)
}
