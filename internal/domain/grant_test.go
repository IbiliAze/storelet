package domain_test

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/IbiliAze/storelet/internal/domain"
)

var expiry = time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

func TestTicketRoundTrip(t *testing.T) {
	bucket, _ := domain.ParseBucketName("avatars")
	key, _ := domain.ParseKey("u42/me.png")
	want := domain.Ticket{
		UploadID: "ID", Client: "web", Bucket: bucket, Key: key, MediaType: mt(t, "image/png"),
		Size: 12, OnlyIfNew: true, ExpiresAt: expiry,
	}
	raw := want.Encode()
	got, err := domain.DecodeTicket(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if got.Pending().String() != "_pending/storelet-ID" {
		t.Errorf("Pending = %q", got.Pending())
	}
}

func TestGrantsRoundTrip(t *testing.T) {
	bucket, _ := domain.ParseBucketName("avatars")
	key, _ := domain.ParseKey("u42/me.png")
	link := domain.LinkGrant{Client: "web", Bucket: bucket, Key: key, ExpiresAt: expiry}
	if got, err := domain.DecodeLinkGrant(link.Encode()); err != nil || !reflect.DeepEqual(got, link) {
		t.Errorf("link: got %+v, %v", got, err)
	}
	upload := domain.UploadGrant{
		Backend: "disk", Path: domain.PendingPath("ID"), MediaType: mt(t, "image/png"), Size: 9, ExpiresAt: expiry,
	}
	if got, err := domain.DecodeUploadGrant(upload.Encode()); err != nil || !reflect.DeepEqual(got, upload) {
		t.Errorf("upload: got %+v, %v", got, err)
	}
}

func TestGrantsRefuseWhatStoreletNeverWrote(t *testing.T) {
	bad := []string{
		``, `{`, `{}`, `[]`,
		`{"id":"x","client":"c","bucket":"BAD","key":"a","type":"image/png","size":1,"exp":1}`,
		`{"id":"x","client":"c","bucket":"b","key":"../a","type":"image/png","size":1,"exp":1}`,
		`{"id":"x","client":"c","bucket":"b","key":"a","type":"png","size":1,"exp":1}`,
		`{"backend":"d","path":"receipts/secret.pdf","type":"image/png","size":1,"exp":1}`,
		`{"backend":"d","path":"_pending/invoice.pdf","type":"image/png","size":1,"exp":1}`,
		`{"backend":"d","path":"_pending/storelet-x","type":"nope","size":1,"exp":1}`,
		`{"path":"_pending/storelet-x","type":"image/png","size":1,"exp":1}`,
	}
	for _, raw := range bad {
		if _, err := domain.DecodeTicket([]byte(raw)); !errors.Is(err, domain.ErrInvalidGrant) {
			t.Errorf("DecodeTicket(%s) err = %v", raw, err)
		}
		if _, err := domain.DecodeUploadGrant([]byte(raw)); !errors.Is(err, domain.ErrInvalidGrant) {
			t.Errorf("DecodeUploadGrant(%s) err = %v", raw, err)
		}
	}
	for _, raw := range bad[:6] {
		if _, err := domain.DecodeLinkGrant([]byte(raw)); !errors.Is(err, domain.ErrInvalidGrant) {
			t.Errorf("DecodeLinkGrant(%s) err = %v", raw, err)
		}
	}
}

func TestExpired(t *testing.T) {
	if domain.Expired(expiry, expiry.Add(-time.Second)) || !domain.Expired(expiry, expiry) {
		t.Error("a grant is good until its expiry and not at it")
	}
}
