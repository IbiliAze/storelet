package servers

import (
	"context"
	"crypto/rand"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// S3 is a bucket of the test's own, and a plain client to look into it with.
type S3 struct {
	Endpoint, Bucket, AccessKeyID, SecretAccessKey string

	Client *s3.Client
}

// NewS3 makes a bucket on the server that STORELET_TEST_S3_ENDPOINT names.
func NewS3(t *testing.T) S3 {
	t.Helper()
	b := S3{
		Endpoint: Need(t, "STORELET_TEST_S3_ENDPOINT"), Bucket: "storelet-" + strings.ToLower(rand.Text()[:12]),
		AccessKeyID: "storelet", SecretAccessKey: "storelet-secret", // what compose.dev.yaml gives the server
	}
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	b.Client = s3.New(s3.Options{
		Region: "us-east-1", BaseEndpoint: &b.Endpoint, UsePathStyle: true, HTTPClient: &http.Client{Transport: transport},
		Credentials: credentials.NewStaticCredentialsProvider(b.AccessKeyID, b.SecretAccessKey, ""),
	})
	if _, err := b.Client.CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: &b.Bucket}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := b.remove(context.WithoutCancel(t.Context())); err != nil { // that context has ended by now
			t.Errorf("a bucket stays behind: %v", err)
		}
	})
	return b
}

// remove takes the bucket away. In SeaweedFS each one takes up a volume, and
// there are only so many: after a few dozen runs it would refuse every file.
func (b S3) remove(ctx context.Context) error {
	for files := s3.NewListObjectsV2Paginator(b.Client, &s3.ListObjectsV2Input{Bucket: &b.Bucket}); files.HasMorePages(); {
		page, err := files.NextPage(ctx)
		if err != nil {
			return err
		}
		for _, f := range page.Contents {
			if _, err := b.Client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &b.Bucket, Key: f.Key}); err != nil {
				return err
			}
		}
	}
	_, err := b.Client.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: &b.Bucket})
	return err
}
