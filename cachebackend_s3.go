package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// s3OpTimeout bounds each individual S3 API call so a broken endpoint cannot
// stall a scan or maintenance pass.
const s3OpTimeout = 30 * time.Second

type s3CacheBackend struct {
	client   *s3.Client
	bucket   string
	root     string // "<prefix>/v2" without leading/trailing slashes
	staging  string // local temp dir for in-progress objects
	endpoint string // as configured, "" means the AWS default endpoint
}

// s3Config carries the validated S3 settings from the configuration file.
type s3Config struct {
	endpoint  string
	region    string
	bucket    string
	prefix    string
	accessKey string
	secretKey string
	pathStyle bool
}

// validateS3Config checks the S3 configuration and returns a normalized copy.
// Bucket and both credential fields are required; endpoint may be empty for
// the AWS default endpoint. Secrets never appear in errors or logs.
func validateS3Config(cfg s3Config) (s3Config, error) {
	out := cfg
	out.bucket = strings.TrimSpace(out.bucket)
	out.prefix = strings.Trim(strings.TrimSpace(out.prefix), "/")
	out.region = strings.TrimSpace(out.region)
	if out.region == "" {
		out.region = "us-east-1"
	}
	if out.prefix == "" {
		out.prefix = "nzb-monkey-go"
	}
	if out.bucket == "" {
		return out, fmt.Errorf("cache_s3_bucket is required for cache_backend = \"s3\"")
	}
	if strings.Contains(out.bucket, "/") || out.bucket == "." || out.bucket == ".." {
		return out, fmt.Errorf("cache_s3_bucket %q is not a valid bucket name", out.bucket)
	}
	if out.accessKey == "" || out.secretKey == "" {
		return out, fmt.Errorf("cache_s3_access_key and cache_s3_secret_key are required for cache_backend = \"s3\"")
	}
	if out.endpoint != "" {
		u, err := url.Parse(out.endpoint)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return out, fmt.Errorf("cache_s3_endpoint %q is not a valid URL", out.endpoint)
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return out, fmt.Errorf("cache_s3_endpoint %q must use http or https", out.endpoint)
		}
	}
	if strings.Contains(out.prefix, "..") {
		return out, fmt.Errorf("cache_s3_prefix must not contain '..'")
	}
	return out, nil
}

func newS3CacheBackend(cfg s3Config) (*s3CacheBackend, error) {
	awsCfg := aws.Config{
		Region:      cfg.region,
		Credentials: credentials.NewStaticCredentialsProvider(cfg.accessKey, cfg.secretKey, ""),
	}
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		o.UsePathStyle = cfg.pathStyle
		if cfg.endpoint != "" {
			o.BaseEndpoint = aws.String(cfg.endpoint)
		}
	})
	staging, err := os.MkdirTemp("", "nzb-monkey-go-s3staging-")
	if err != nil {
		return nil, fmt.Errorf("failed to create S3 staging directory: %v", err)
	}
	return &s3CacheBackend{
		client:   client,
		bucket:   cfg.bucket,
		root:     path.Join(cfg.prefix, cacheLayoutVersion),
		staging:  staging,
		endpoint: cfg.endpoint,
	}, nil
}

func (b *s3CacheBackend) description() string {
	endpoint := b.endpoint
	if endpoint == "" {
		endpoint = "AWS"
	}
	return fmt.Sprintf("S3 cache at s3://%s/%s (%s)", b.bucket, b.root, endpoint)
}

func (b *s3CacheBackend) stagingDir() string {
	return b.staging
}

func (b *s3CacheBackend) groupPrefix(serverKey, groupKey string) string {
	return b.root + "/" + serverKey + "/" + groupKey + "/"
}

// withTimeout wraps one S3 operation with the per-call timeout.
func (b *s3CacheBackend) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, s3OpTimeout)
}

// listPrefix collects recognized block objects below one key prefix,
// following pagination.
func (b *s3CacheBackend) listPrefix(ctx context.Context, prefix string) ([]cacheObject, error) {
	var objects []cacheObject
	var continuationToken *string
	for {
		callCtx, cancel := b.withTimeout(ctx)
		out, err := b.client.ListObjectsV2(callCtx, &s3.ListObjectsV2Input{
			Bucket:            aws.String(b.bucket),
			Prefix:            aws.String(prefix),
			ContinuationToken: continuationToken,
		})
		cancel()
		if err != nil {
			return nil, err
		}
		for _, item := range out.Contents {
			key := aws.ToString(item.Key)
			block, _, _, ok := parseBlockKey(path.Base(key))
			if !ok {
				continue
			}
			obj := cacheObject{
				key:   key,
				block: block,
				size:  aws.ToInt64(item.Size),
			}
			if item.LastModified != nil {
				obj.published = *item.LastModified
			}
			objects = append(objects, obj)
		}
		if out.IsTruncated == nil || !*out.IsTruncated {
			break
		}
		continuationToken = out.NextContinuationToken
	}
	return objects, nil
}

func (b *s3CacheBackend) listGroup(ctx context.Context, serverKey, groupKey string) ([]cacheObject, error) {
	return b.listPrefix(ctx, b.groupPrefix(serverKey, groupKey))
}

func (b *s3CacheBackend) listAll(ctx context.Context) ([]cacheObject, error) {
	return b.listPrefix(ctx, b.root+"/")
}

func (b *s3CacheBackend) open(ctx context.Context, obj cacheObject) (io.ReadCloser, error) {
	callCtx, cancel := b.withTimeout(ctx)
	out, err := b.client.GetObject(callCtx, &s3.GetObjectInput{
		Bucket: aws.String(b.bucket),
		Key:    aws.String(obj.key),
	})
	if err != nil {
		cancel()
		return nil, err
	}
	// the cancel is tied to the body lifetime: the timeout covers the whole
	// streamed read, not just the request - a stalled body read must not
	// block a scan forever
	return &cancelOnCloseReader{ReadCloser: out.Body, cancel: cancel}, nil
}

func (b *s3CacheBackend) resultKey(serverKey, groupKey, name string) string {
	return b.groupPrefix(serverKey, groupKey) + "results/" + name
}

func (b *s3CacheBackend) openNamed(ctx context.Context, serverKey, groupKey, name string) (io.ReadCloser, time.Time, error) {
	callCtx, cancel := b.withTimeout(ctx)
	out, err := b.client.GetObject(callCtx, &s3.GetObjectInput{
		Bucket: aws.String(b.bucket),
		Key:    aws.String(b.resultKey(serverKey, groupKey, name)),
	})
	if err != nil {
		cancel()
		var nsk *types.NoSuchKey
		if errors.As(err, &nsk) {
			return nil, time.Time{}, os.ErrNotExist
		}
		var nfe *types.NotFound
		if errors.As(err, &nfe) {
			return nil, time.Time{}, os.ErrNotExist
		}
		return nil, time.Time{}, err
	}
	var published time.Time
	if out.LastModified != nil {
		published = *out.LastModified
	}
	return &cancelOnCloseReader{ReadCloser: out.Body, cancel: cancel}, published, nil
}

func (b *s3CacheBackend) publishNamed(ctx context.Context, serverKey, groupKey, name, tmpPath string) error {
	file, err := os.Open(tmpPath)
	if err != nil {
		os.Remove(tmpPath)
		return err
	}
	callCtx, cancel := b.withTimeout(ctx)
	_, err = b.client.PutObject(callCtx, &s3.PutObjectInput{
		Bucket: aws.String(b.bucket),
		Key:    aws.String(b.resultKey(serverKey, groupKey, name)),
		Body:   file,
	})
	cancel()
	file.Close()
	os.Remove(tmpPath)
	return err
}

// cancelOnCloseReader cancels the operation context when the body is closed.
type cancelOnCloseReader struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (r *cancelOnCloseReader) Close() error {
	err := r.ReadCloser.Close()
	r.cancel()
	return err
}

func (b *s3CacheBackend) publish(ctx context.Context, serverKey, groupKey string, block uint64, dateStr string, tmpPath string) (cacheObject, error) {
	key := b.groupPrefix(serverKey, groupKey) + blockKey(block, dateStr, mintGeneration())
	file, err := os.Open(tmpPath)
	if err != nil {
		os.Remove(tmpPath)
		return cacheObject{}, err
	}
	info, statErr := file.Stat()
	callCtx, cancel := b.withTimeout(ctx)
	_, err = b.client.PutObject(callCtx, &s3.PutObjectInput{
		Bucket: aws.String(b.bucket),
		Key:    aws.String(key),
		Body:   file,
	})
	cancel()
	file.Close()
	os.Remove(tmpPath)
	if err != nil {
		return cacheObject{}, err
	}
	if statErr != nil {
		return cacheObject{}, statErr
	}
	return cacheObject{
		key:       key,
		block:     block,
		size:      info.Size(),
		published: time.Now(),
	}, nil
}

func (b *s3CacheBackend) delete(ctx context.Context, obj cacheObject) error {
	callCtx, cancel := b.withTimeout(ctx)
	_, err := b.client.DeleteObject(callCtx, &s3.DeleteObjectInput{
		Bucket: aws.String(b.bucket),
		Key:    aws.String(obj.key),
	})
	cancel()
	return err
}
