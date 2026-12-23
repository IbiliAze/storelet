package servers_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/IbiliAze/storelet/test/servers"
)

func TestABucketIsGoneAfterItsTest(t *testing.T) {
	servers.Need(t, "STORELET_TEST_S3_ENDPOINT")
	var used servers.S3
	t.Run("a test", func(t *testing.T) {
		used = servers.NewS3(t)
		for _, key := range []string{"a.txt", "a folder/b.txt"} {
			if _, err := used.Client.PutObject(t.Context(), &s3.PutObjectInput{Bucket: &used.Bucket, Key: aws.String(key), Body: strings.NewReader("text")}); err != nil {
				t.Fatal(err)
			}
		}
	})
	_, err := used.Client.HeadBucket(t.Context(), &s3.HeadBucketInput{Bucket: &used.Bucket})
	if _, gone := errors.AsType[*types.NotFound](err); !gone {
		t.Errorf("err = %v, want not found", err)
	}
}
