package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

const (
	objectStagingBucket = "owlet-staging"
	objectMediaBucket   = "owlet-media"
	objectRequestLimit  = 20 * time.Second
	objectUploadTTL     = 24 * time.Hour
)

type objectStorageConfig struct {
	Endpoint, PublicEndpoint, AccessKey, SecretKey, Region string
	PilotUserID                                            string
	DirectUpload, ReadFirst                                bool
}

func objectStorageConfigFromEnv() objectStorageConfig {
	return objectStorageConfig{
		Endpoint: os.Getenv("OBJECT_STORAGE_ENDPOINT"), PublicEndpoint: os.Getenv("OBJECT_STORAGE_PUBLIC_ENDPOINT"),
		AccessKey: os.Getenv("OBJECT_STORAGE_ACCESS_KEY"), SecretKey: os.Getenv("OBJECT_STORAGE_SECRET_KEY"),
		PilotUserID: os.Getenv("OBJECT_STORAGE_PILOT_USER_ID"),
		Region:      env("OBJECT_STORAGE_REGION", "us-east-1"), DirectUpload: env("OBJECT_STORAGE_DIRECT_UPLOAD", "false") == "true",
		ReadFirst: env("OBJECT_STORAGE_READ_FIRST", "false") == "true",
	}
}

type objectStorage struct {
	client *s3.Client
	signer *s3.PresignClient
}

func newObjectStorage(cfg objectStorageConfig) (*objectStorage, error) {
	if cfg.Endpoint == "" && cfg.PublicEndpoint == "" && cfg.AccessKey == "" && cfg.SecretKey == "" && !cfg.DirectUpload && !cfg.ReadFirst {
		return nil, nil
	}
	for _, endpoint := range []string{cfg.Endpoint, cfg.PublicEndpoint} {
		u, err := url.Parse(endpoint)
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
			u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
			return nil, errors.New("object storage endpoints must be absolute HTTP origins")
		}
	}
	if cfg.AccessKey == "" || cfg.SecretKey == "" {
		return nil, errors.New("object storage credentials are required")
	}
	client := func(endpoint string) *s3.Client {
		return s3.New(s3.Options{
			BaseEndpoint: aws.String(strings.TrimRight(endpoint, "/")), UsePathStyle: true, Region: cfg.Region,
			Credentials:                aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, "")),
			RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
			ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
		})
	}
	return &objectStorage{client: client(cfg.Endpoint), signer: s3.NewPresignClient(client(cfg.PublicEndpoint))}, nil
}

func (s *objectStorage) signPart(ctx context.Context, key, uploadID string, part int32, length int64) (string, error) {
	r, err := s.signer.PresignUploadPart(ctx, &s3.UploadPartInput{
		Bucket: aws.String(objectStagingBucket), Key: aws.String(key), UploadId: aws.String(uploadID),
		PartNumber: aws.Int32(part), ContentLength: aws.Int64(length),
	}, s3.WithPresignExpires(10*time.Minute))
	if err != nil {
		return "", err
	}
	u, err := url.Parse(r.URL)
	if err != nil || !strings.Contains(";"+u.Query().Get("X-Amz-SignedHeaders")+";", ";content-length;") {
		return "", errors.New("upload part URL must sign the expected content length")
	}
	return r.URL, nil
}

func (s *objectStorage) listParts(ctx context.Context, key, uploadID string) ([]types.Part, error) {
	pager := s3.NewListPartsPaginator(s.client, &s3.ListPartsInput{
		Bucket: aws.String(objectStagingBucket), Key: aws.String(key), UploadId: aws.String(uploadID),
	})
	var parts []types.Part
	for pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		parts = append(parts, page.Parts...)
	}
	return parts, nil
}

func (s *objectStorage) copyToMedia(ctx context.Context, stagingKey, mediaKey string) error {
	_, err := s.client.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket: aws.String(objectMediaBucket), Key: aws.String(mediaKey),
		CopySource: aws.String(objectStagingBucket + "/" + stagingKey),
	})
	return err
}

func (s *objectStorage) presignRead(ctx context.Context, key string, head bool) (string, error) {
	if head {
		r, err := s.signer.PresignHeadObject(ctx, &s3.HeadObjectInput{
			Bucket: aws.String(objectMediaBucket), Key: aws.String(key),
		}, s3.WithPresignExpires(30*time.Minute))
		if err != nil {
			return "", err
		}
		return r.URL, nil
	}
	r, err := s.signer.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(objectMediaBucket), Key: aws.String(key),
	}, s3.WithPresignExpires(30*time.Minute))
	if err != nil {
		return "", err
	}
	return r.URL, nil
}

func (s *objectStorage) delete(ctx context.Context, bucket, key string) error {
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	return err
}

func (s *objectStorage) abort(ctx context.Context, key, uploadID string) error {
	_, err := s.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
		Bucket: aws.String(objectStagingBucket), Key: aws.String(key), UploadId: aws.String(uploadID),
	})
	if objectErrorCode(err) == "NoSuchUpload" {
		return nil
	}
	return err
}

func objectErrorCode(err error) string {
	var coded interface{ ErrorCode() string }
	if errors.As(err, &coded) {
		return coded.ErrorCode()
	}
	return ""
}

func (s *objectStorage) check(ctx context.Context) error {
	for _, bucket := range []string{objectStagingBucket, objectMediaBucket} {
		_, err := s.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(bucket)})
		if err != nil {
			return fmt.Errorf("check object bucket %s: %w", bucket, err)
		}
	}
	return nil
}
