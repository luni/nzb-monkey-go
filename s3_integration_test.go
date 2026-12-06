package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// s3TestEnv carries the opt-in integration settings. The tests only run when
// NZB_TEST_S3_ENDPOINT is set - everything else has defaults suited for a
// local SeaweedFS/garage instance without authentication.
type s3TestEnv struct {
	endpoint  string
	region    string
	accessKey string
	secretKey string
}

func s3TestSettings(t *testing.T) s3TestEnv {
	t.Helper()
	endpoint := os.Getenv("NZB_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("NZB_TEST_S3_ENDPOINT not set - skipping S3 integration test")
	}
	env := s3TestEnv{
		endpoint:  endpoint,
		region:    os.Getenv("NZB_TEST_S3_REGION"),
		accessKey: os.Getenv("NZB_TEST_S3_ACCESS_KEY"),
		secretKey: os.Getenv("NZB_TEST_S3_SECRET_KEY"),
	}
	if env.region == "" {
		env.region = "us-east-1"
	}
	if env.accessKey == "" {
		env.accessKey = "nzbtest"
	}
	if env.secretKey == "" {
		env.secretKey = "nzbtest"
	}
	return env
}

func (e s3TestEnv) client() *s3.Client {
	return s3.NewFromConfig(aws.Config{
		Region:      e.region,
		Credentials: credentials.NewStaticCredentialsProvider(e.accessKey, e.secretKey, ""),
	}, func(o *s3.Options) {
		o.UsePathStyle = true
		o.BaseEndpoint = aws.String(e.endpoint)
	})
}

// setupS3Test creates a uniquely named test bucket plus a backend rooted at a
// unique prefix and registers cleanup that removes only test-owned objects
// and the test bucket itself.
func setupS3Test(t *testing.T) (*s3CacheBackend, string) {
	t.Helper()
	env := s3TestSettings(t)
	var rnd [4]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		t.Fatal(err)
	}
	bucket := fmt.Sprintf("nzb-test-%d-%s", os.Getpid(), hex.EncodeToString(rnd[:]))
	client := env.client()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil {
		t.Fatalf("failed to create test bucket: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cleanupCancel()
		// purge every object in the test-owned bucket, then the bucket
		var token *string
		for {
			out, err := client.ListObjectsV2(cleanupCtx, &s3.ListObjectsV2Input{
				Bucket:            aws.String(bucket),
				ContinuationToken: token,
			})
			if err != nil {
				return
			}
			for _, item := range out.Contents {
				_, _ = client.DeleteObject(cleanupCtx, &s3.DeleteObjectInput{
					Bucket: aws.String(bucket),
					Key:    item.Key,
				})
			}
			if out.IsTruncated == nil || !*out.IsTruncated {
				break
			}
			token = out.NextContinuationToken
		}
		_, _ = client.DeleteBucket(cleanupCtx, &s3.DeleteBucketInput{Bucket: aws.String(bucket)})
	})

	cfg, err := validateS3Config(s3Config{
		endpoint:  env.endpoint,
		region:    env.region,
		bucket:    bucket,
		prefix:    "integration-test",
		accessKey: env.accessKey,
		secretKey: env.secretKey,
		pathStyle: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	backend, err := newS3CacheBackend(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return backend, bucket
}

func TestS3BackendRoundtrip(t *testing.T) {
	backend, _ := setupS3Test(t)
	ctx := context.Background()
	lines := []string{"100\tsubject\tfrom\tdate\t<id>\t\t100\t10"}

	obj, err := backend.publish(ctx, testServerKey, testGroupKey, 7, "20250125", writeGzStaging(t, backend, lines))
	if err != nil {
		t.Fatalf("publish failed: %v", err)
	}
	// the staging file must be consumed
	if entries, _ := os.ReadDir(backend.stagingDir()); len(entries) != 0 {
		t.Fatalf("staging file not consumed: %v", entries)
	}

	objects, err := backend.listGroup(ctx, testServerKey, testGroupKey)
	if err != nil {
		t.Fatalf("listGroup failed: %v", err)
	}
	if len(objects) != 1 || objects[0].block != 7 {
		t.Fatalf("unexpected listing: %+v", objects)
	}
	if objects[0].published.IsZero() {
		t.Fatal("LastModified must be populated for TTL accounting")
	}

	rc, err := backend.open(ctx, obj)
	if err != nil {
		t.Fatalf("open failed: %v", err)
	}
	scan := newTestScan(ctx, nil, backend, "x", 0)
	gotLines, err := scan.scanGzLines(rc)
	rc.Close()
	if err != nil {
		t.Fatalf("read failed: %v", err)
	}
	if len(gotLines) != 1 || gotLines[0] != lines[0] {
		t.Fatalf("unexpected content: %v", gotLines)
	}

	all, err := backend.listAll(ctx)
	if err != nil {
		t.Fatalf("listAll failed: %v", err)
	}
	if len(all) != 1 {
		t.Fatalf("listAll expected 1 object, got %d", len(all))
	}

	if err := backend.delete(ctx, obj); err != nil {
		t.Fatalf("delete failed: %v", err)
	}
	objects, err = backend.listGroup(ctx, testServerKey, testGroupKey)
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 0 {
		t.Fatal("object not deleted")
	}
	// deleting a missing object must not explode - best effort semantics
	if err := backend.delete(ctx, obj); err != nil {
		t.Logf("re-deleting a missing object returned: %v (acceptable)", err)
	}
}

func TestS3BackendConcurrentGenerations(t *testing.T) {
	backend, _ := setupS3Test(t)
	ctx := context.Background()

	// concurrent publications of the same block with different dates
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i, date := range []string{"20250120", "20250121", "20250122", "20250123"} {
		wg.Add(1)
		go func(i int, date string) {
			defer wg.Done()
			line := fmt.Sprintf("%d\tsubject\tfrom\tdate\t<id%d>\t\t100\t10", 100+i, i)
			_, err := backend.publish(ctx, testServerKey, testGroupKey, 3, date, writeGzStaging(t, backend, []string{line}))
			errs <- err
		}(i, date)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent publish failed: %v", err)
		}
	}
	objects, err := backend.listGroup(ctx, testServerKey, testGroupKey)
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 4 {
		t.Fatalf("expected 4 generations, got %d", len(objects))
	}
	keys := map[string]bool{}
	for _, obj := range objects {
		if keys[obj.key] {
			t.Fatal("generation keys must be unique")
		}
		keys[obj.key] = true
	}
	// deterministic selection of exactly one object
	sel1 := selectObjects(objects, 0, time.Now())
	sel2 := selectObjects(objects, 0, time.Now())
	if len(sel1) != 1 || sel1[3].key != sel2[3].key {
		t.Fatal("selection must be deterministic")
	}
}

func TestS3BackendPagination(t *testing.T) {
	backend, _ := setupS3Test(t)
	ctx := context.Background()

	// publish enough objects to force pagination (> 1000 keys in one
	// namespace) - tiny objects, concurrently written
	const count = 1005
	var wg sync.WaitGroup
	errs := make(chan error, count)
	sem := make(chan struct{}, 16)
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			// distinct blocks in one group namespace; generations
			// make keys unique even for repeats
			line := fmt.Sprintf("%d\ta\tb\tc\t<d>\t\t1\t1", i)
			_, err := backend.publish(ctx, testServerKey, testGroupKey, uint64(i), "20250125", writeGzStaging(t, backend, []string{line}))
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("publish failed: %v", err)
		}
	}
	objects, err := backend.listGroup(ctx, testServerKey, testGroupKey)
	if err != nil {
		t.Fatalf("paginated listing failed: %v", err)
	}
	if len(objects) != count {
		t.Fatalf("expected %d objects across pages, got %d", count, len(objects))
	}
}

func TestS3BackendTTLFiltering(t *testing.T) {
	backend, _ := setupS3Test(t)
	ctx := context.Background()
	obj, err := backend.publish(ctx, testServerKey, testGroupKey, 1, "20250125", writeGzStaging(t, backend, []string{"1\ta\tb\tc\t<d>\t\t1\t1"}))
	if err != nil {
		t.Fatal(err)
	}
	objects, err := backend.listGroup(ctx, testServerKey, testGroupKey)
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 1 {
		t.Fatalf("expected 1 object, got %d", len(objects))
	}
	now := time.Now()
	// a TTL of hours keeps the just-published object
	if sel := selectObjects(objects, time.Hour, now); len(sel) != 1 {
		t.Fatal("fresh object must survive a generous TTL")
	}
	// a nanosecond TTL filters everything published in the past - this is
	// deterministic because LastModified is always before the check
	if sel := selectObjects(objects, time.Nanosecond, now); len(sel) != 0 {
		t.Fatal("tiny TTL must filter the already-published object")
	}
	// the publication time comes from S3 LastModified, not the local clock
	if objects[0].published.After(now.Add(time.Minute)) {
		t.Fatalf("implausible LastModified: %v (object key %s)", objects[0].published, obj.key)
	}
}

// TestS3CacheFillAndHit runs a full scan against the S3 backend: the first
// scan fills the cache, the second must be served without any OVER request.
func TestS3CacheFillAndHit(t *testing.T) {
	backend, _ := setupS3Test(t)
	needles := map[int]string{
		120: "s3-needle [01/01] - \"s3-needle.part01.rar\" yEnc (1/1)",
	}
	server := newFakeNNTPServer(t, noiseHandler(needles))
	pool := testPool(t, server.port())

	scan := newTestScan(context.Background(), pool, backend, "s3-needle", 0)
	nzbFiles, err := scan.run(100, 300)
	if err != nil {
		t.Fatalf("first scan failed: %v", err)
	}
	if len(nzbFiles) != 1 || len(nzbFiles[0].Files) != 1 {
		t.Fatalf("expected the needle, got %+v", nzbFiles)
	}
	objects, err := backend.listGroup(context.Background(), testServerKey, testGroupKey)
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 1 {
		t.Fatalf("expected the block in S3, got %d objects", len(objects))
	}

	server.overRanges.Store(0)
	scan2 := newTestScan(context.Background(), pool, backend, "s3-needle", 0)
	nzbFiles, err = scan2.run(100, 300)
	if err != nil {
		t.Fatalf("second scan failed: %v", err)
	}
	if got := server.overRanges.Load(); got != 0 {
		t.Fatalf("expected 0 OVER requests on S3 cache hit, got %d", got)
	}
	if len(nzbFiles) != 1 || len(nzbFiles[0].Files) != 1 {
		t.Fatalf("expected the needle from the S3 cache, got %+v", nzbFiles)
	}
	if scan2.cachedRead.Load() != 201 {
		t.Fatalf("expected 201 cache-served messages, got %d", scan2.cachedRead.Load())
	}
}

// TestS3BackendAWSStyleConfig verifies that an AWS-style configuration (no
// endpoint override) constructs a working backend instance - it must not
// require the endpoint to be set.
func TestS3BackendAWSStyleConfig(t *testing.T) {
	cfg, err := validateS3Config(s3Config{
		endpoint:  "",
		region:    "eu-central-1",
		bucket:    "some-bucket",
		accessKey: "ak",
		secretKey: "sk",
		pathStyle: false,
	})
	if err != nil {
		t.Fatalf("AWS-style config rejected: %v", err)
	}
	backend, err := newS3CacheBackend(cfg)
	if err != nil {
		t.Fatalf("backend construction failed: %v", err)
	}
	if !strings.Contains(backend.description(), "AWS") {
		t.Fatalf("description should identify the AWS default endpoint: %s", backend.description())
	}
	if strings.Contains(backend.description(), "sk") {
		t.Fatal("description must never contain secrets")
	}
}
