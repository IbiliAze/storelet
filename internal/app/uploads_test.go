package app_test

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/IbiliAze/storelet/internal/app"
	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
	"github.com/IbiliAze/storelet/internal/testkit"
)

func (w *world) start(data []byte, declared string) app.StartedUpload {
	w.t.Helper()
	up, err := w.svc.StartUpload(as("web"), app.StartUploadInput{
		Bucket: "avatars", Key: "u/me.png", MediaType: declared, Size: int64(len(data)),
	})
	if err != nil {
		w.t.Fatal(err)
	}
	return up
}

func TestASignedUploadAppearsOnlyOnceChecked(t *testing.T) {
	w := newWorld(t)
	up := w.start(testkit.PNG, "image/png")
	if want := w.clock.Now().Add(app.DefaultUploadTTL); !up.ExpiresAt.Equal(want) {
		t.Errorf("expires at %v, want %v", up.ExpiresAt, want)
	}
	if got := up.Request.Headers["Content-Type"]; got != "image/png" {
		t.Errorf("signed for a file of type %q", got)
	}

	w.main.Upload(up.Request, testkit.PNG)
	if got := w.main.Paths(); !slices.Equal(got, []string{"_pending/storelet-id1"}) {
		t.Fatalf("before the check: %v; want it in the holding area alone", got)
	}

	o, err := w.svc.CompleteUpload(as("web"), up.Ticket)
	if err != nil {
		t.Fatal(err)
	}
	if o.Key.String() != "u/me.png" || o.MediaType.String() != "image/png" || o.Size != int64(len(testkit.PNG)) {
		t.Errorf("object = %+v", o)
	}
	if got := w.main.Paths(); !slices.Equal(got, []string{"avatars/u/me.png"}) {
		t.Errorf("after the check: %v", got)
	}
	w.wantAudit(
		ports.AuditEntry{Client: "web", Action: "write", Bucket: "avatars", Target: "u/me.png", Decision: "allow", Outcome: "ok"},
		ports.AuditEntry{Client: "web", Action: "write", Bucket: "avatars", Target: "u/me.png", Decision: "allow", Outcome: "ok"},
	)
}

// The answer to a completed upload can be lost on the way. Asking again must
// give the same answer, not an error.
func TestCompletingTwiceGivesTheSameObject(t *testing.T) {
	w := newWorld(t)
	up := w.start(testkit.PNG, "image/png")
	w.main.Upload(up.Request, testkit.PNG)
	first, err := w.svc.CompleteUpload(as("web"), up.Ticket)
	if err != nil {
		t.Fatal(err)
	}
	second, err := w.svc.CompleteUpload(as("web"), up.Ticket)
	if err != nil || first != second {
		t.Errorf("second = %+v, %v; want %+v", second, err, first)
	}

	// Once somebody has put another file there, it is no longer this upload's.
	w.mustPut("avatars", "u/me.png", testkit.JPEG)
	_, err = w.svc.CompleteUpload(as("web"), up.Ticket)
	wantErr(t, err, app.ErrUploadMissing)
}

// The signed request can work for a while after the upload is complete, and
// whoever holds it is not the one who holds the ticket. A second file sent with
// it must not get in when the ticket is used again.
func TestACompletedUploadIsNotReplacedByASecondFile(t *testing.T) {
	w := newWorld(t)
	up := w.start(testkit.PNG, "image/png")
	w.main.Upload(up.Request, testkit.PNG)
	first, err := w.svc.CompleteUpload(as("web"), up.Ticket)
	if err != nil {
		t.Fatal(err)
	}
	other := slices.Clone(testkit.PNG)
	other[len(other)-1]++
	w.main.Upload(up.Request, other)
	if second, err := w.svc.CompleteUpload(as("web"), up.Ticket); err != nil || first != second {
		t.Errorf("second = %+v, %v; want %+v", second, err, first)
	}
	// Nor when the provider fails to say, for once, that the first is there.
	w.main.Before = failOnce("Stat", ports.ErrUnavailable)
	_, err = w.svc.CompleteUpload(as("web"), up.Ticket)
	wantErr(t, err, ports.ErrUnavailable)
	if got, err := w.svc.Stat(nobody, "avatars", "u/me.png"); err != nil || got.Object != first {
		t.Errorf("stored = %+v, %v; want %+v", got.Object, err, first)
	}
}

// A move is two steps on most backends. A caller who hangs up between them would
// leave the file at its key and in the holding area too, from where the same
// ticket could put it over a newer one later.
func TestAMoveIsFinishedThoughTheCallerIsGone(t *testing.T) {
	w := newWorld(t)
	up := w.start(testkit.PNG, "image/png")
	w.main.Upload(up.Request, testkit.PNG)
	ctx, hangUp := context.WithCancel(as("web"))
	w.main.Before = func(method string, _ domain.Path) error {
		if method == "Promote" {
			hangUp()
		}
		return nil
	}
	if _, err := w.svc.CompleteUpload(ctx, up.Ticket); err != nil || ctx.Err() == nil {
		t.Fatalf("CompleteUpload: %v; and the caller: %v", err, ctx.Err())
	}
	if got := w.main.Paths(); !slices.Equal(got, []string{"avatars/u/me.png"}) {
		t.Errorf("paths = %v; want the file at its key alone", got)
	}
}

// Nobody may be left to send a better one, and this one must not stay.
func TestARefusedUploadIsDeletedThoughTheCallerIsGone(t *testing.T) {
	w := newWorld(t)
	up := w.start(testkit.PNG, "image/png")
	w.main.Upload(up.Request, testkit.Program[:len(testkit.PNG)])
	ctx, hangUp := context.WithCancel(as("web"))
	w.main.WrapBody = func(body io.ReadCloser) io.ReadCloser {
		hangUp()
		return body
	}
	_, err := w.svc.CompleteUpload(ctx, up.Ticket)
	wantErr(t, err, domain.ErrTypeMismatch)
	if left := w.main.Paths(); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

// An upload can be far bigger than storelet's memory. How it begins says what it
// is.
func TestCompletingReadsNoMoreThanTheBeginning(t *testing.T) {
	w := newWorld(t)
	up := w.start(testkit.PNG, "image/png")
	w.main.Upload(up.Request, testkit.PNG)
	var read bytes.Buffer
	w.main.WrapBody = func(body io.ReadCloser) io.ReadCloser { return io.NopCloser(io.TeeReader(body, &read)) }
	if _, err := w.svc.CompleteUpload(as("web"), up.Ticket); err != nil {
		t.Fatal(err)
	}
	if read.Len() != 3<<10 {
		t.Errorf("read %d bytes of %d", read.Len(), len(testkit.PNG))
	}
}

// A file can still be on its way when its signed request runs out, and whoever
// sent it must be able to say that it is there.
func TestATicketOutlivesItsRequest(t *testing.T) {
	w := newWorld(t)
	up := w.start(testkit.PNG, "image/png")
	w.main.Upload(up.Request, testkit.PNG)
	w.clock.Advance(app.DefaultUploadTTL + app.TicketGrace - time.Second)
	if _, err := w.svc.CompleteUpload(as("web"), up.Ticket); err != nil {
		t.Error(err)
	}
}

// Two requests to complete one upload can cross: a double click, or a caller
// that gave up waiting and asked again. Both get what they asked for.
func TestCompletingTwiceAtOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		at     string
		answer error
	}{
		"while it is looked at":                     {"Get", nil},
		"while it is moved":                         {"Promote", nil},
		"while it is moved, seen as another change": {"Promote", ports.ErrChanged},
		"while it is moved, seen as a taken key":    {"Promote", ports.ErrAlreadyExists},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			up := w.start(testkit.PNG, "image/png")
			w.main.Upload(up.Request, testkit.PNG)
			var other domain.Object
			crossed := false
			w.main.Before = func(method string, _ domain.Path) error {
				if method == tc.at && !crossed {
					crossed = true
					var err error
					if other, err = w.svc.CompleteUpload(as("web"), up.Ticket); err != nil {
						t.Errorf("the other: %v", err)
					}
					return tc.answer
				}
				return nil
			}
			if o, err := w.svc.CompleteUpload(as("web"), up.Ticket); err != nil || o != other {
				t.Errorf("got %+v, %v; want %+v", o, err, other)
			}
		})
	}
}

// A crash after the move and before the holding area is emptied must not make
// "only if new" refuse the upload's own file.
func TestCompletingAfterAHalfFinishedMove(t *testing.T) {
	w := newWorld(t)
	up, err := w.svc.StartUpload(as("web"), app.StartUploadInput{
		Bucket: "avatars", Key: "a.png", MediaType: "image/png", Size: int64(len(testkit.PNG)), OnlyIfNew: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	w.main.Upload(up.Request, testkit.PNG)
	if _, err := w.svc.CompleteUpload(as("web"), up.Ticket); err != nil {
		t.Fatal(err)
	}
	w.main.Upload(up.Request, testkit.PNG)
	if _, err := w.svc.CompleteUpload(as("web"), up.Ticket); err != nil {
		t.Errorf("err = %v; the file there is this upload's own", err)
	}
}

func TestCompleteOnlyIfNew(t *testing.T) {
	w := newWorld(t)
	up, err := w.svc.StartUpload(as("web"), app.StartUploadInput{
		Bucket: "avatars", Key: "a.png", MediaType: "image/png", Size: int64(len(testkit.PNG)), OnlyIfNew: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	w.main.Upload(up.Request, testkit.PNG)
	w.mustPut("avatars", "a.png", testkit.JPEG)
	_, err = w.svc.CompleteUpload(as("web"), up.Ticket)
	wantErr(t, err, ports.ErrAlreadyExists)
	if got := w.main.Paths(); !slices.Equal(got, []string{"avatars/a.png"}) {
		t.Errorf("paths = %v; the refused upload must be gone", got)
	}
}

func TestAnUploadThatBreaksTheRulesIsDeleted(t *testing.T) {
	big := append(slices.Clone(testkit.PNG), 1)
	for name, tc := range map[string]struct {
		sent []byte
		want error
	}{
		"a program called a picture":   {testkit.Program[:len(testkit.PNG)], domain.ErrTypeMismatch},
		"not the size it said":         {big, app.ErrSizeMismatch},
		"bigger than the bucket takes": {append(slices.Clone(testkit.PNG), make([]byte, 10_000)...), domain.ErrTooLarge},
		"nothing at all":               {nil, app.ErrSizeMismatch},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			up := w.start(testkit.PNG, "image/png")
			w.main.Upload(up.Request, tc.sent)
			_, err := w.svc.CompleteUpload(as("web"), up.Ticket)
			wantErr(t, err, tc.want)
			if left := w.main.Paths(); len(left) != 0 {
				t.Errorf("left behind: %v", left)
			}
		})
	}
}

func TestAnUploadSwappedDuringTheCheck(t *testing.T) {
	for _, at := range []string{"Get", "Promote"} {
		t.Run("before "+at, func(t *testing.T) {
			w := newWorld(t)
			up := w.start(testkit.PNG, "image/png")
			w.main.Upload(up.Request, testkit.PNG)
			w.main.Before = func(method string, _ domain.Path) error {
				if method == at {
					w.main.Set("_pending/storelet-id1", testkit.Program, "image/png")
				}
				return nil
			}
			_, err := w.svc.CompleteUpload(as("web"), up.Ticket)
			wantErr(t, err, ports.ErrChanged)
			if left := w.main.Paths(); len(left) != 0 {
				t.Errorf("left behind: %v", left)
			}
		})
	}
}

func TestCompleteBeforeTheFileArrives(t *testing.T) {
	w := newWorld(t)
	up := w.start(testkit.PNG, "image/png")
	_, err := w.svc.CompleteUpload(as("web"), up.Ticket)
	wantErr(t, err, app.ErrUploadMissing)
}

// Each refusal is in the audit record, with as much as the ticket tells.
func TestTickets(t *testing.T) {
	for name, tc := range map[string]struct {
		as     string
		ticket string // "" for the real one
		later  time.Duration
		want   error
		audit  ports.AuditEntry
	}{
		"junk":            {"web", "junk", 0, app.ErrInvalidTicket, ports.AuditEntry{Client: "web", Outcome: "invalid_ticket"}},
		"empty inside":    {"web", testkit.Sealer{}.Seal(domain.PurposeTicket, []byte("{}")), 0, app.ErrInvalidTicket, ports.AuditEntry{Client: "web", Outcome: "invalid_ticket"}},
		"somebody else's": {"viewer", "", 0, app.ErrInvalidTicket, ports.AuditEntry{Client: "viewer", Bucket: "avatars", Target: "u/me.png", Outcome: "invalid_ticket"}},
		"too late":        {"web", "", app.DefaultUploadTTL + app.TicketGrace, app.ErrTicketExpired, ports.AuditEntry{Client: "web", Bucket: "avatars", Target: "u/me.png", Outcome: "ticket_expired"}},
		"signed out":      {"", "", 0, app.ErrUnauthenticated, ports.AuditEntry{Outcome: "unauthenticated"}},
		// Nor does it say whether what was sent is a ticket at all.
		"signed out, with junk": {"", "junk", 0, app.ErrUnauthenticated, ports.AuditEntry{Outcome: "unauthenticated"}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			up := w.start(testkit.PNG, "image/png")
			w.main.Upload(up.Request, testkit.PNG)
			w.audit.Take()
			w.clock.Advance(tc.later)
			ctx := nobody
			if tc.as != "" {
				ctx = as(tc.as)
			}
			_, err := w.svc.CompleteUpload(ctx, cmp.Or(tc.ticket, up.Ticket))
			wantErr(t, err, tc.want)
			tc.audit.Action, tc.audit.Decision = "write", "deny"
			w.wantAudit(tc.audit)
		})
	}
}

func TestALostPermissionStopsAnUploadHalfWay(t *testing.T) {
	w := newWorld(t)
	up := w.start(testkit.PNG, "image/png")
	w.main.Upload(up.Request, testkit.PNG)

	d := deps(t, w.clock, w.main, w.cdn, w.audit)
	policy, err := app.NewPolicy([]app.RuleSpec{{Client: "web", Bucket: "avatars", Actions: []string{"read"}}}, d.Buckets)
	if err != nil {
		t.Fatal(err)
	}
	d.Policy = policy
	svc, err := app.New(d)
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.CompleteUpload(as("web"), up.Ticket)
	wantErr(t, err, app.ErrForbidden)
}

func TestStartUploadRefusals(t *testing.T) {
	good := app.StartUploadInput{Bucket: "avatars", Key: "a.png", MediaType: "image/png", Size: 100}
	for name, tc := range map[string]struct {
		change func(*app.StartUploadInput)
		want   error
	}{
		"a bad key":           {func(in *app.StartUploadInput) { in.Key = "_pending/x" }, domain.ErrInvalidKey},
		"no type":             {func(in *app.StartUploadInput) { in.MediaType = "" }, domain.ErrInvalidMediaType},
		"a type not allowed":  {func(in *app.StartUploadInput) { in.MediaType = "video/mp4" }, domain.ErrTypeNotAllowed},
		"no size":             {func(in *app.StartUploadInput) { in.Size = 0 }, app.ErrEmptyFile},
		"too large":           {func(in *app.StartUploadInput) { in.Size = 10_001 }, domain.ErrTooLarge},
		"a negative lifetime": {func(in *app.StartUploadInput) { in.ExpiresIn = -minute }, app.ErrInvalidExpiry},
		"too long a lifetime": {func(in *app.StartUploadInput) { in.ExpiresIn = app.MaxUploadTTL + time.Second }, app.ErrInvalidExpiry},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			in := good
			tc.change(&in)
			_, err := w.svc.StartUpload(as("web"), in)
			wantErr(t, err, tc.want)
		})
	}

	w := newWorld(t)
	longest := good
	longest.ExpiresIn = app.MaxUploadTTL
	if up, err := w.svc.StartUpload(as("web"), longest); err != nil || !up.ExpiresAt.Equal(w.clock.Now().Add(app.MaxUploadTTL)) {
		t.Errorf("the longest there is: %+v, %v", up, err)
	}
	w.main.MaxSigned = 50 // this provider takes less in one request than the bucket allows
	_, err := w.svc.StartUpload(as("web"), good)
	wantErr(t, err, domain.ErrTooLarge)
}

func TestCompletePassesBackendFailuresOn(t *testing.T) {
	// None of these say anything is wrong with the upload itself.
	for _, failure := range []error{ports.ErrUnavailable, context.Canceled, context.DeadlineExceeded, errors.New("a surprise")} {
		for _, at := range []string{"Stat", "Get", "Promote"} {
			t.Run(at+" "+failure.Error(), func(t *testing.T) {
				w := newWorld(t)
				up := w.start(testkit.PNG, "image/png")
				w.main.Upload(up.Request, testkit.PNG)
				w.main.Before = failAt(at, failure)
				_, err := w.svc.CompleteUpload(as("web"), up.Ticket)
				wantErr(t, err, failure)
				w.main.Before = nil
				if _, err := w.svc.CompleteUpload(as("web"), up.Ticket); err != nil {
					t.Errorf("trying again: %v", err)
				}
			})
		}
	}
}

func TestCompleteWhenTheFinalPlaceCannotBeRead(t *testing.T) {
	w := newWorld(t)
	up := w.start(testkit.PNG, "image/png")
	w.main.Upload(up.Request, testkit.PNG)
	w.main.Before = func(method string, p domain.Path) error {
		if method == "Stat" && !p.IsPending() {
			return ports.ErrUnavailable
		}
		return nil
	}
	_, err := w.svc.CompleteUpload(as("web"), up.Ticket)
	wantErr(t, err, ports.ErrUnavailable)
	if got := w.main.Paths(); !slices.Equal(got, []string{"_pending/storelet-id1"}) {
		t.Errorf("paths = %v; want the upload still waiting", got)
	}
}

// Another request may have completed the upload, and the provider does not say.
// Then nothing is known, and nothing may be thrown away.
func TestCompleteWhenNobodyCanSayWhatBecameOfTheUpload(t *testing.T) {
	for _, moved := range []error{ports.ErrNotFound, ports.ErrChanged, ports.ErrAlreadyExists} {
		t.Run(moved.Error(), func(t *testing.T) {
			w := newWorld(t)
			up := w.start(testkit.PNG, "image/png")
			w.main.Upload(up.Request, testkit.PNG)
			asked := false
			w.main.Before = func(method string, _ domain.Path) error {
				switch {
				case method == "Promote":
					asked = true
					return moved
				case method == "Stat" && asked:
					return ports.ErrUnavailable
				}
				return nil
			}
			_, err := w.svc.CompleteUpload(as("web"), up.Ticket)
			wantErr(t, err, ports.ErrUnavailable)
			if got := w.main.Paths(); !slices.Equal(got, []string{"_pending/storelet-id1"}) {
				t.Errorf("paths = %v; want the upload still waiting", got)
			}
		})
	}
}

func TestCompleteReportsAReadThatStops(t *testing.T) {
	w := newWorld(t)
	up := w.start(testkit.PNG, "image/png")
	w.main.Upload(up.Request, testkit.PNG)
	w.main.WrapBody = stops
	_, err := w.svc.CompleteUpload(as("web"), up.Ticket)
	wantErr(t, err, ports.ErrUnavailable)
}

// failOnce fails a method's next call, and no other.
func failOnce(method string, err error) func(string, domain.Path) error {
	failed := false
	return func(m string, _ domain.Path) error {
		if m == method && !failed {
			failed = true
			return err
		}
		return nil
	}
}

func failAt(method string, err error) func(string, domain.Path) error {
	return func(m string, _ domain.Path) error {
		if m == method {
			return err
		}
		return nil
	}
}

func TestSweep(t *testing.T) {
	w := newWorld(t)
	w.main.Set("_pending/storelet-old", testkit.PNG, "image/png")
	w.cdn.Set("_pending/storelet-old", testkit.PNG, "image/png")
	w.main.Set("avatars/old.png", testkit.PNG, "image/png")
	w.main.Set("_pending/invoice.pdf", testkit.PDF, "application/pdf") // from before there was a storelet
	w.clock.Advance(24 * time.Hour)
	w.main.Set("_pending/storelet-new", testkit.PNG, "image/png")

	n, err := w.svc.Sweep(nobody, 24*time.Hour)
	if err != nil || n != 2 {
		t.Fatalf("Sweep = %d, %v; want 2", n, err)
	}
	swept := w.audit.Take()
	slices.SortFunc(swept, func(a, b ports.AuditEntry) int { return cmp.Compare(a.Target, b.Target) })
	if want := []ports.AuditEntry{
		{At: w.clock.Now(), Action: "sweep", Target: "cdn", Decision: "allow", Outcome: "ok"},
		{At: w.clock.Now(), Action: "sweep", Target: "main", Decision: "allow", Outcome: "ok"},
	}; !slices.Equal(swept, want) {
		t.Errorf("audit = %+v, want %+v", swept, want)
	}
	if got := w.main.Paths(); !slices.Equal(got, []string{"_pending/invoice.pdf", "_pending/storelet-new", "avatars/old.png"}) {
		t.Errorf("left: %v", got)
	}
}

func TestSweepGoesThroughEveryPage(t *testing.T) {
	w := newWorld(t)
	for i := range 2*app.MaxListLimit + 5 {
		w.main.Set(domain.PendingPath(time.Duration(i).String()).String(), nil, "image/png")
	}
	w.clock.Advance(48 * time.Hour)
	if n, err := w.svc.Sweep(nobody, 24*time.Hour); err != nil || n != 2*app.MaxListLimit+5 {
		t.Errorf("Sweep = %d, %v", n, err)
	}
}

// Whoever sends a file may be able to make it stay. That must not keep the
// sweep from everything that comes after it.
func TestSweepGoesPastAFileThatStays(t *testing.T) {
	w := newWorld(t)
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		w.main.Set(domain.PendingPath(id).String(), testkit.PNG, "image/png")
	}
	w.clock.Advance(48 * time.Hour)
	held := errors.New("there is a lease on it")
	w.main.Before = func(method string, p domain.Path) error {
		if method == "Delete" && (p == domain.PendingPath("b") || p == domain.PendingPath("d")) {
			return fmt.Errorf("%w: %w", ports.ErrUnavailable, held)
		}
		return nil
	}
	w.audit.Take()
	n, err := w.svc.Sweep(nobody, 24*time.Hour)
	if n != 3 || !slices.Equal(w.main.Paths(), []string{"_pending/storelet-b", "_pending/storelet-d"}) {
		t.Errorf("%d deleted, and left: %v", n, w.main.Paths())
	}
	if !errors.Is(err, held) || !strings.Contains(err.Error(), "2 could not be deleted") || !strings.Contains(err.Error(), "_pending/storelet-b") {
		t.Errorf("err = %v; want how many stay, and why the first does", err)
	}
	if failed := slices.ContainsFunc(w.audit.Take(), func(e ports.AuditEntry) bool { return e.Target == "main" && e.Outcome != "ok" }); !failed {
		t.Error("the audit log says that all went well")
	}
}

// What went wrong first may be why the rest did.
func TestSweepSaysAllThatWentWrong(t *testing.T) {
	w := newWorld(t)
	for i := range app.MaxListLimit + 1 {
		w.main.Set(domain.PendingPath(strconv.Itoa(i)).String(), nil, "image/png")
	}
	w.clock.Advance(48 * time.Hour)
	held, down := errors.New("there is a lease on it"), errors.New("the provider is down")
	pages := 0
	w.main.Before = func(method string, _ domain.Path) error {
		if method == "List" {
			if pages++; pages == 2 {
				return down
			}
		}
		if method == "Delete" {
			return held
		}
		return nil
	}
	if n, err := w.svc.Sweep(nobody, 24*time.Hour); n != 0 || !errors.Is(err, held) || !errors.Is(err, down) || !strings.HasPrefix(err.Error(), `backend "main": `) {
		t.Errorf("Sweep = %d, %v; want both reasons, and where", n, err)
	}
}

func TestSweepStopsWhenItIsToldTo(t *testing.T) {
	w := newWorld(t)
	for _, id := range []string{"a", "b", "c"} {
		w.main.Set(domain.PendingPath(id).String(), testkit.PNG, "image/png")
	}
	w.clock.Advance(48 * time.Hour)
	ctx, stop := context.WithCancel(nobody)
	tried := 0
	w.main.Before = func(method string, _ domain.Path) error {
		if method == "Delete" {
			tried++
			stop()
			return context.Canceled
		}
		return nil
	}
	if n, err := w.svc.Sweep(ctx, 24*time.Hour); n != 0 || tried != 1 || !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "could not be deleted") {
		t.Errorf("Sweep = %d, %v, after %d attempts", n, err, tried)
	}
}

// One provider being down must not stop the others from being swept.
func TestSweepCarriesOnPastAFailure(t *testing.T) {
	for _, at := range []string{"List", "Delete"} {
		w := newWorld(t)
		w.main.Set("_pending/storelet-old", testkit.PNG, "image/png")
		w.cdn.Set("_pending/storelet-old", testkit.PNG, "image/png")
		w.clock.Advance(48 * time.Hour)
		w.cdn.Before = failAt(at, ports.ErrUnavailable)
		n, err := w.svc.Sweep(nobody, 24*time.Hour)
		wantErr(t, err, ports.ErrUnavailable)
		if n != 1 || len(w.main.Paths()) != 0 {
			t.Errorf("%s: n = %d, main still has %v", at, n, w.main.Paths())
		}
	}
}

// Nor must one that is slow. Here it does not answer until the other is done.
func TestSweepDoesNotWaitForOneBackendToBeginAnother(t *testing.T) {
	for _, slow := range []string{"main", "cdn"} {
		w := newWorld(t)
		w.main.Set("_pending/storelet-old", testkit.PNG, "image/png")
		w.cdn.Set("_pending/storelet-old", testkit.PNG, "image/png")
		w.clock.Advance(48 * time.Hour)
		ctx, cancel := context.WithTimeout(nobody, 10*time.Second)
		defer cancel()
		waits, other := w.main, w.cdn
		if slow == "cdn" {
			waits, other = w.cdn, w.main
		}
		done := make(chan struct{})
		other.Before = func(method string, _ domain.Path) error {
			if method == "Delete" {
				close(done)
			}
			return nil
		}
		waits.Before = func(method string, _ domain.Path) error {
			if method == "List" {
				select {
				case <-done:
				case <-ctx.Done():
				}
			}
			return ctx.Err()
		}
		if n, err := w.svc.Sweep(ctx, 24*time.Hour); err != nil || n != 2 {
			t.Errorf("with %s slow: Sweep = %d, %v", slow, n, err)
		}
	}
}
