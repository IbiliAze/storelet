package app_test

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/IbiliAze/storelet/internal/app"
	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
	"github.com/IbiliAze/storelet/internal/testkit"
)

func token(t *testing.T, url string) string {
	t.Helper()
	tok, ok := strings.CutPrefix(url, "https://media.example.com/v1/transfers/")
	if !ok {
		t.Fatalf("%q is not on storelet's own address", url)
	}
	return tok
}

func TestALinkOpensOneFileForAWhile(t *testing.T) {
	w := newWorld(t)
	w.mustPut("receipts", "u/1.pdf", testkit.PDF)
	link, err := w.svc.CreateLink(as("web"), app.CreateLinkInput{Bucket: "receipts", Key: "u/1.pdf", ExpiresIn: 10 * minute})
	if err != nil {
		t.Fatal(err)
	}
	if !link.ExpiresAt.Equal(w.clock.Now().Add(10 * minute)) {
		t.Errorf("expires at %v", link.ExpiresAt)
	}
	tok := token(t, link.URL)

	w.audit.Take()
	res, err := w.svc.FollowLink(nobody, app.FollowLinkInput{Token: tok, Range: "bytes=0-3"})
	if err != nil {
		t.Fatal(err)
	}
	if got := string(readAll(t, res.Body)); got != "%PDF" {
		t.Errorf("got %q", got)
	}
	w.wantAudit(ports.AuditEntry{Client: "web", Action: "follow-link", Bucket: "receipts", Target: "u/1.pdf", Decision: "allow", Outcome: "ok"})

	// The headers of a download count here as they do at the file's own address.
	res, err = w.svc.FollowLink(nobody, app.FollowLinkInput{Token: tok, IfNoneMatch: res.Object.ETag.Quoted()})
	if err != nil || !res.NotModified {
		t.Errorf("If-None-Match: %+v, %v; want not modified", res, err)
	}
	res, err = w.svc.FollowLink(nobody, app.FollowLinkInput{Token: tok, Range: "bytes=0-3", IfRange: `"older"`})
	if err != nil || len(readAll(t, res.Body)) != len(testkit.PDF) {
		t.Errorf("If-Range of another version: %+v, %v; want the whole file", res, err)
	}

	w.clock.Advance(10 * minute)
	w.audit.Take()
	_, err = w.svc.FollowLink(nobody, app.FollowLinkInput{Token: tok})
	wantErr(t, err, app.ErrLinkExpired)
	w.wantAudit(ports.AuditEntry{Client: "web", Action: "follow-link", Bucket: "receipts", Target: "u/1.pdf", Decision: "deny", Outcome: "link_expired"})
}

// A provider signs an address for GET alone, so looking must not lead there.
func TestALinkIsLookedAtWithoutOpeningOrRedirecting(t *testing.T) {
	w := newWorld(t)
	put := w.mustPut("media", "a.png", testkit.PNG)
	d := deps(t, w.clock, w.main, w.cdn, w.audit)
	d.Buckets[2].Public = false // a public file's link is its own address
	svc, err := app.New(d)
	if err != nil {
		t.Fatal(err)
	}
	link, err := svc.CreateLink(as("web"), app.CreateLinkInput{Bucket: "media", Key: "a.png"})
	if err != nil {
		t.Fatal(err)
	}
	in := app.FollowLinkInput{Token: token(t, link.URL)}
	if res, err := svc.FollowLink(nobody, in); err != nil || res.RedirectURL == "" {
		t.Fatalf("this bucket is one that redirects: %+v, %v", res, err)
	}
	in.Describe = true
	res, err := svc.FollowLink(nobody, in)
	if err != nil || res.RedirectURL != "" || res.Body != nil || res.Object != put {
		t.Errorf("res = %+v, %v; want the file described and no more", res, err)
	}
}

func TestAPublicFilesLinkIsItsAddress(t *testing.T) {
	w := newWorld(t)
	w.mustPut("avatars", "u/1.png", testkit.PNG)
	link, err := w.svc.CreateLink(as("viewer"), app.CreateLinkInput{Bucket: "avatars", Key: "u/1.png"})
	if err != nil {
		t.Fatal(err)
	}
	if link.URL != "https://media.example.com/v1/buckets/avatars/objects/u/1.png" || !link.ExpiresAt.IsZero() {
		t.Errorf("link = %+v", link)
	}
}

func TestLinkRefusals(t *testing.T) {
	w := newWorld(t)
	w.mustPut("receipts", "u/1.pdf", testkit.PDF)
	for name, tc := range map[string]struct {
		ctx  context.Context
		in   app.CreateLinkInput
		want error
	}{
		"a bad key":       {as("web"), app.CreateLinkInput{Bucket: "receipts", Key: "/"}, domain.ErrInvalidKey},
		"no such file":    {as("web"), app.CreateLinkInput{Bucket: "receipts", Key: "u/2.pdf"}, ports.ErrNotFound},
		"not theirs":      {as("viewer"), app.CreateLinkInput{Bucket: "receipts", Key: "u/1.pdf"}, app.ErrBucketNotFound},
		"signed out":      {nobody, app.CreateLinkInput{Bucket: "receipts", Key: "u/1.pdf"}, app.ErrUnauthenticated},
		"too long":        {as("web"), app.CreateLinkInput{Bucket: "receipts", Key: "u/1.pdf", ExpiresIn: app.MaxLinkTTL + time.Second}, app.ErrInvalidExpiry},
		"before it began": {as("web"), app.CreateLinkInput{Bucket: "receipts", Key: "u/1.pdf", ExpiresIn: -1}, app.ErrInvalidExpiry},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := w.svc.CreateLink(tc.ctx, tc.in)
			wantErr(t, err, tc.want)
		})
	}
	link, err := w.svc.CreateLink(as("web"), app.CreateLinkInput{Bucket: "receipts", Key: "u/1.pdf", ExpiresIn: app.MaxLinkTTL})
	if err != nil || !link.ExpiresAt.Equal(w.clock.Now().Add(app.MaxLinkTTL)) {
		t.Errorf("the longest there is: %+v, %v", link, err)
	}
}

func TestALinkIsOnlyAsGoodAsTheClientBehindIt(t *testing.T) {
	w := newWorld(t)
	w.mustPut("receipts", "u/1.pdf", testkit.PDF)
	link, err := w.svc.CreateLink(as("web"), app.CreateLinkInput{Bucket: "receipts", Key: "u/1.pdf"})
	if err != nil {
		t.Fatal(err)
	}
	for name, rules := range map[string][]app.RuleSpec{
		"the client is gone from the config": nil,
		"it may read something else now":     {{Client: "web", Bucket: "receipts", Prefix: "v/", Actions: []string{"read"}}},
	} {
		d := deps(t, w.clock, w.main, w.cdn, w.audit)
		if d.Policy, err = app.NewPolicy(rules, d.Buckets); err != nil {
			t.Fatal(err)
		}
		svc, err := app.New(d)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = svc.FollowLink(nobody, app.FollowLinkInput{Token: token(t, link.URL)}); app.Code(err) != "invalid_link" {
			t.Errorf("%s: err = %v; want one that says nothing but that the link is no good", name, err)
		}
	}
}

func TestForgedLinks(t *testing.T) {
	w := newWorld(t)
	seal := testkit.Sealer{}.Seal
	up := w.start(testkit.PNG, "image/png")
	for name, tok := range map[string]string{
		"junk": "junk", "empty inside": seal(domain.PurposeLink, []byte("{}")), "an upload's ticket": up.Ticket,
	} {
		w.audit.Take()
		_, err := w.svc.FollowLink(nobody, app.FollowLinkInput{Token: tok})
		if app.Code(err) != "invalid_link" {
			t.Errorf("%s: err = %v", name, err)
		}
		w.wantAudit(ports.AuditEntry{Action: "follow-link", Decision: "deny", Outcome: "invalid_link"})
	}
}

func grant(w *world, change func(*domain.UploadGrant)) string {
	g := domain.UploadGrant{
		Backend: "main", Path: domain.RawPath("_pending/storelet-x"), MediaType: testkit.MediaType("image/png"),
		Size: int64(len(testkit.PNG)), ExpiresAt: w.clock.Now().Add(minute),
	}
	if change != nil {
		change(&g)
	}
	return testkit.Sealer{}.Seal(domain.PurposeTransfer, g.Encode())
}

func TestReceiveTransfer(t *testing.T) {
	w := newWorld(t)
	in := app.TransferInput{Token: grant(w, nil), Body: reader(testkit.PNG), Size: int64(len(testkit.PNG)), MediaType: "image/png"}
	if err := w.svc.ReceiveTransfer(nobody, in); err != nil {
		t.Fatal(err)
	}
	b, err := w.main.Stat(nobody, domain.RawPath("_pending/storelet-x"))
	if err != nil || b.Size != int64(len(testkit.PNG)) || b.MediaType.String() != "image/png" {
		t.Errorf("stored %+v, %v", b, err)
	}
	w.wantAudit(ports.AuditEntry{Action: "transfer", Target: "_pending/storelet-x", Decision: "allow", Outcome: "ok"})
}

func TestReceiveTransferPassesABackendFailureOn(t *testing.T) {
	w := newWorld(t)
	w.main.Before = failAt("Put", ports.ErrUnavailable)
	in := app.TransferInput{Token: grant(w, nil), Body: reader(testkit.PNG), Size: -1, MediaType: "image/png"}
	wantErr(t, w.svc.ReceiveTransfer(nobody, in), ports.ErrUnavailable)
}

func TestReceiveTransferRefusals(t *testing.T) {
	w := newWorld(t)
	size := int64(len(testkit.PNG))
	nothing, known := ports.AuditEntry{Decision: "deny"}, ports.AuditEntry{Decision: "deny", Target: "_pending/storelet-x"}
	audited := map[string]ports.AuditEntry{"junk": nothing, "empty inside": nothing, "another place": known, "expired": known}
	for name, tc := range map[string]struct {
		in   app.TransferInput
		want error
	}{
		"junk":           {app.TransferInput{Token: "junk"}, app.ErrInvalidLink},
		"empty inside":   {app.TransferInput{Token: testkit.Sealer{}.Seal(domain.PurposeTransfer, []byte("{}"))}, app.ErrInvalidLink},
		"another place":  {app.TransferInput{Token: grant(w, func(g *domain.UploadGrant) { g.Backend = "gone" })}, app.ErrInvalidLink},
		"expired":        {app.TransferInput{Token: grant(w, func(g *domain.UploadGrant) { g.ExpiresAt = w.clock.Now() })}, app.ErrLinkExpired},
		"another type":   {app.TransferInput{Token: grant(w, nil), Size: size, MediaType: "image/gif"}, domain.ErrTypeMismatch},
		"no type":        {app.TransferInput{Token: grant(w, nil), Size: size}, domain.ErrTypeMismatch},
		"declared short": {app.TransferInput{Token: grant(w, nil), Size: size - 1, MediaType: "image/png"}, app.ErrSizeMismatch},
		"declared empty": {app.TransferInput{Token: grant(w, nil), Size: 0, MediaType: "image/png"}, app.ErrSizeMismatch},
		"really longer": {app.TransferInput{Token: grant(w, nil), Size: -1, MediaType: "image/png",
			Body: io.MultiReader(bytes.NewReader(testkit.PNG), strings.NewReader("x"))}, domain.ErrTooLarge},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.in.Body == nil {
				tc.in.Body = reader(testkit.PNG)
			}
			w.audit.Take()
			err := w.svc.ReceiveTransfer(nobody, tc.in)
			wantErr(t, err, tc.want)
			if left := w.main.Paths(); len(left) != 0 {
				t.Errorf("left behind: %v", left)
			}
			entry, denied := audited[name]
			if !denied { // leave to send a file is one thing, and what was sent another
				entry = ports.AuditEntry{Decision: "allow", Target: "_pending/storelet-x"}
			}
			entry.Action, entry.Outcome = "transfer", app.Code(err)
			w.wantAudit(entry)
		})
	}
}
