package app_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/IbiliAze/storelet/internal/app"
	"github.com/IbiliAze/storelet/internal/domain"
	"github.com/IbiliAze/storelet/internal/ports"
	"github.com/IbiliAze/storelet/internal/testkit"
)

// moving is a world with one more backend, which no bucket is on yet.
func moving(t *testing.T) (w *world, next *testkit.Memory) {
	t.Helper()
	w = newWorld(t)
	next = testkit.NewMemory(w.clock)
	w.moveTo(app.Backend{Backend: next, Location: "memory:next"})
	t.Cleanup(func() {
		if n := next.Open(); n != 0 {
			t.Errorf("%d copies were opened and never closed", n)
		}
	})
	return w, next
}

func (w *world) moveTo(next app.Backend) {
	w.t.Helper()
	d := deps(w.t, w.clock, w.main, w.cdn, w.audit)
	d.Backends["next"] = next
	svc, err := app.New(d)
	if err != nil {
		w.t.Fatal(err)
	}
	w.svc = svc
}

func TestCopyABucketToAnotherBackend(t *testing.T) {
	w, next := moving(t)
	w.mustPut("receipts", "u/1.pdf", testkit.PDF)
	w.main.Set("Old Receipts/u/2.png", testkit.PNG, "image/png") // older than storelet
	w.main.Set("Old Receipts/not a key.png", testkit.PNG, "image/png")
	w.main.Set("Old Receipts of 2019/u/3.png", testkit.PNG, "image/png") // in no bucket
	w.mustPut("avatars", "a.png", testkit.PNG)

	var copied, unchanged []string
	in := app.CopyInput{Bucket: "receipts", To: "next", Progress: func(file string, o app.CopyOutcome) {
		switch o {
		case app.Copied:
			copied = append(copied, file)
		case app.Unchanged:
			unchanged = append(unchanged, file)
		}
	}}
	w.audit.Take()
	report, err := w.svc.CopyBucket(nobody, in)
	if err != nil {
		t.Fatal(err)
	}
	want := app.CopyReport{Copied: 2, Skipped: 1, Bytes: int64(len(testkit.PDF) + len(testkit.PNG))}
	if report != want {
		t.Errorf("report = %+v, want %+v", report, want)
	}
	if got := next.Paths(); !slices.Equal(got, []string{"Old Receipts/u/1.pdf", "Old Receipts/u/2.png"}) {
		t.Errorf("copied to %v", got)
	}
	if !slices.Equal(copied, []string{"u/1.pdf", "u/2.png"}) || len(unchanged) != 0 {
		t.Errorf("progress: copied %v, unchanged %v", copied, unchanged)
	}
	w.wantAudit(ports.AuditEntry{Action: "copy", Bucket: "receipts", Target: "next", Decision: "allow", Outcome: "ok"})
	if len(w.main.Paths()) != 5 {
		t.Errorf("the source was touched: %v", w.main.Paths())
	}
	b, _ := next.Stat(nobody, domain.RawPath("Old Receipts/u/1.pdf"))
	if b.MediaType.String() != "application/pdf" {
		t.Errorf("the copy's type is %q", b.MediaType)
	}

	// Again: only what changed since, though its size did not.
	w.mustPut("receipts", "u/1.pdf", append(slices.Clone(testkit.PDF[:len(testkit.PDF)-1]), 1))
	copied = nil
	report, err = w.svc.CopyBucket(nobody, in)
	if err != nil || report.Copied != 1 || report.Unchanged != 1 {
		t.Errorf("second run = %+v, %v; want 1 copied and 1 unchanged", report, err)
	}
	if !slices.Equal(copied, []string{"u/1.pdf"}) || !slices.Equal(unchanged, []string{"u/2.png"}) {
		t.Errorf("progress of the second run: copied %v, unchanged %v", copied, unchanged)
	}
}

// Many providers' etags stand for the bytes alone, and those did not change.
func TestCopyBringsACorrectedType(t *testing.T) {
	w, next := moving(t)
	path := domain.RawPath("Old Receipts/u/1.csv")
	in := app.CopyInput{Bucket: "receipts", To: "next"}
	for _, mediaType := range []string{"text/plain", "text/csv"} {
		w.main.Set(path.String(), []byte("a,b"), mediaType)
		if report, err := w.svc.CopyBucket(nobody, in); err != nil || report.Copied != 1 {
			t.Errorf("as %s: %+v, %v; want it copied", mediaType, report, err)
		}
		if got, err := next.Stat(nobody, path); err != nil || got.MediaType.String() != mediaType {
			t.Errorf("the copy = %+v, %v; want %s", got, err, mediaType)
		}
		w.clock.Advance(time.Hour)
	}
	if report, err := w.svc.CopyBucket(nobody, in); err != nil || report.Unchanged != 1 {
		t.Errorf("and then: %+v, %v; want it left alone", report, err)
	}
}

// Only reading a copy back shows that it is a good one. What was not read back
// must not be there for the next run, which would take it for one that was.
func TestACopyThatWasNotCheckedDoesNotStay(t *testing.T) {
	for name, spoil := range map[string]func(next *testkit.Memory, stop func()) ports.Backend{
		"it cannot be read back": func(next *testkit.Memory, _ func()) ports.Backend {
			next.Before = failOnce("Get", ports.ErrUnavailable)
			return next
		},
		"it stops coming when it is read back": func(next *testkit.Memory, _ func()) ports.Backend {
			next.WrapBody = func(io.ReadCloser) io.ReadCloser { return io.NopCloser(broken{}) }
			return next
		},
		"the command is stopped": func(next *testkit.Memory, stop func()) ports.Backend {
			next.Stored = stop
			return next
		},
		"it differs": func(next *testkit.Memory, _ func()) ports.Backend { return &corruptingBackend{Memory: next} },
		"nobody heard that it was stored": func(next *testkit.Memory, _ func()) ports.Backend {
			return &silentBackend{Memory: next}
		},
		"and nobody waits for ever to clear it up": func(next *testkit.Memory, stop func()) ports.Backend {
			next.Stored = stop
			return &timedBackend{Memory: next, t: t}
		},
	} {
		t.Run(name, func(t *testing.T) {
			w, next := moving(t)
			w.mustPut("receipts", "u/1.pdf", testkit.PDF)
			ctx, stop := context.WithCancel(nobody)
			defer stop()
			in := app.CopyInput{Bucket: "receipts", To: "next"}
			w.moveTo(app.Backend{Backend: spoil(next, stop), Location: "memory:next"})
			if report, err := w.svc.CopyBucket(ctx, in); err == nil || !strings.Contains(err.Error(), "u/1.pdf") || strings.Contains(err.Error(), "next run") {
				t.Errorf("report = %+v, %v; want an error that names the file", report, err)
			}
			if left := next.Paths(); len(left) != 0 {
				t.Errorf("left on the other side: %v", left)
			}
		})
	}
}

func TestACopyThatWasNotCheckedAndCannotBeDeleted(t *testing.T) {
	refused := errors.New("this key may not do that")
	for _, stuck := range []string{"Delete", "Stat"} {
		t.Run(stuck, func(t *testing.T) {
			w, next := moving(t)
			w.mustPut("receipts", "u/1.pdf", testkit.PDF)
			stored := false
			next.Stored = func() { stored = true }
			next.Before = func(method string, _ domain.Path) error {
				if method == "Get" {
					return ports.ErrDamaged
				}
				if method == stuck && stored {
					return refused
				}
				return nil
			}
			_, err := w.svc.CopyBucket(nobody, app.CopyInput{Bucket: "receipts", To: "next"})
			if !errors.Is(err, ports.ErrDamaged) || !errors.Is(err, refused) || !strings.Contains(err.Error(), "u/1.pdf") || !strings.Contains(err.Error(), "before the next run") {
				t.Errorf("err = %v; want both reasons, the file, and what to do", err)
			}
		})
	}
}

// A copy that nobody can describe is made again by the next run, so there is
// nothing for the operator to do about it.
func TestACopyThatWasNotCheckedAndIsDamaged(t *testing.T) {
	w, next := moving(t)
	w.mustPut("receipts", "u/1.pdf", testkit.PDF)
	stored := false
	next.Stored = func() { stored = true }
	next.Before = func(method string, _ domain.Path) error {
		if stored && method != "Delete" {
			return ports.ErrDamaged
		}
		return nil
	}
	in := app.CopyInput{Bucket: "receipts", To: "next"}
	if _, err := w.svc.CopyBucket(nobody, in); !errors.Is(err, ports.ErrDamaged) || strings.Contains(err.Error(), "before the next run") {
		t.Errorf("err = %v", err)
	}
	next.Before = failOnce("Stat", ports.ErrDamaged)
	if report, err := w.svc.CopyBucket(nobody, in); err != nil || report.Copied != 1 {
		t.Errorf("the next run: %+v, %v; want it copied", report, err)
	}
}

// What was there before the copy is not the copy's to delete.
func TestACopyThatWasNeverStoredTakesNothingWithIt(t *testing.T) {
	w, next := moving(t)
	w.mustPut("receipts", "u/1.pdf", testkit.PDF)
	next.Set("Old Receipts/u/1.pdf", testkit.PNG, "image/png")
	next.Before = failAt("Put", ports.ErrUnavailable)
	_, err := w.svc.CopyBucket(nobody, app.CopyInput{Bucket: "receipts", To: "next"})
	wantErr(t, err, ports.ErrUnavailable)
	if left := next.Paths(); len(left) != 1 {
		t.Errorf("left on the other side: %v", left)
	}
}

// A copy can say what it was made from and still be cut short.
func TestCopyDoesNotTrustACopyOfAnotherSize(t *testing.T) {
	w, next := moving(t)
	w.mustPut("receipts", "u/1.pdf", testkit.PDF)
	in := app.CopyInput{Bucket: "receipts", To: "next"}
	if _, err := w.svc.CopyBucket(nobody, in); err != nil {
		t.Fatal(err)
	}
	path := domain.RawPath("Old Receipts/u/1.pdf")
	whole, err := next.Stat(nobody, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := next.Put(nobody, ports.PutInput{Path: path, Body: reader(testkit.PDF[:9]), Size: 9, MediaType: whole.MediaType, Marker: whole.Marker}); err != nil {
		t.Fatal(err)
	}
	if report, err := w.svc.CopyBucket(nobody, in); err != nil || report.Copied != 1 {
		t.Errorf("report = %+v, %v; want it copied again", report, err)
	}
}

// What was deleted between two copies, or was on the other backend all along,
// would turn up in the bucket once it is switched. The operator is told, and
// decides: a copy deletes nothing.
func TestCopySaysWhatOnlyTheOtherBackendHas(t *testing.T) {
	w, next := moving(t)
	w.mustPut("receipts", "u/1.pdf", testkit.PDF)
	w.mustPut("receipts", "u/2.pdf", testkit.PDF)
	if _, err := w.svc.CopyBucket(nobody, app.CopyInput{Bucket: "receipts", To: "next"}); err != nil {
		t.Fatal(err)
	}
	if err := w.main.Delete(nobody, domain.RawPath("Old Receipts/u/1.pdf")); err != nil {
		t.Fatal(err)
	}
	next.Set("Old Receipts/not a key.png", testkit.PNG, "image/png") // storelet could never serve it
	next.Set("elsewhere/x.png", testkit.PNG, "image/png")

	var extra []string
	report, err := w.svc.CopyBucket(nobody, app.CopyInput{Bucket: "receipts", To: "next", Progress: func(file string, o app.CopyOutcome) {
		if o == app.Extra {
			extra = append(extra, file)
		}
	}})
	if want := (app.CopyReport{Unchanged: 1, Extra: 1}); err != nil || report != want {
		t.Errorf("report = %+v, %v, want %+v", report, err, want)
	}
	if !slices.Equal(extra, []string{"u/1.pdf"}) {
		t.Errorf("extra = %v", extra)
	}
	if len(next.Paths()) != 4 {
		t.Errorf("the copy deleted something: %v", next.Paths())
	}
}

// Nobody stops using a bucket for its first copy.
func TestCopyWhileFilesAreDeleted(t *testing.T) {
	w, next := moving(t)
	for _, key := range []string{"u/1.pdf", "u/2.pdf", "u/3.pdf"} {
		w.mustPut("receipts", key, testkit.PDF)
	}
	next.Set("Old Receipts/u/2.pdf", testkit.PNG, "image/png") // from an earlier copy
	w.main.Before = func(method string, p domain.Path) error {
		if method == "Get" && p.String() == "Old Receipts/u/2.pdf" {
			return ports.ErrNotFound // deleted since it was listed
		}
		return nil
	}
	var gone []string
	report, err := w.svc.CopyBucket(nobody, app.CopyInput{Bucket: "receipts", To: "next", Progress: func(file string, o app.CopyOutcome) {
		if o == app.Gone {
			gone = append(gone, file)
		}
	}})
	if want := (app.CopyReport{Copied: 2, Gone: 1, Extra: 1, Bytes: int64(2 * len(testkit.PDF))}); err != nil || report != want {
		t.Errorf("report = %+v, %v, want %+v", report, err, want)
	}
	if !slices.Equal(gone, []string{"u/2.pdf"}) {
		t.Errorf("gone = %v", gone)
	}

	// A copy that is not there to be read back is another matter.
	w.mustPut("receipts", "u/4.pdf", testkit.PDF)
	next.Before = func(method string, _ domain.Path) error {
		if method == "Get" {
			return ports.ErrNotFound
		}
		return nil
	}
	if _, err := w.svc.CopyBucket(nobody, app.CopyInput{Bucket: "receipts", To: "next"}); !errors.Is(err, ports.ErrNotFound) || !strings.Contains(err.Error(), "u/4.pdf") {
		t.Errorf("a copy that vanished: err = %v", err)
	}
}

// A disk that is failing is a good reason to move, so the files that can be
// read are copied, and the command still does not pass for a success.
func TestCopyIsNotCompleteWithoutTheDamagedFiles(t *testing.T) {
	w, next := moving(t)
	for _, key := range []string{"u/1.pdf", "u/2.pdf", "u/3.pdf"} {
		w.mustPut("receipts", key, testkit.PDF)
	}
	w.main.Before = func(method string, p domain.Path) error {
		if method == "Get" && p.String() == "Old Receipts/u/2.pdf" {
			return ports.ErrDamaged
		}
		return nil
	}
	w.main.Damaged = []string{"objects/3f"} // nobody can say which file this was
	next.Set("Old Receipts/u/old.pdf", testkit.PDF, "application/pdf")

	told := map[string]app.CopyOutcome{}
	report, err := w.svc.CopyBucket(nobody, app.CopyInput{Bucket: "receipts", To: "next", Progress: func(file string, o app.CopyOutcome) { told[file] = o }})
	wantErr(t, err, app.ErrCopyIncomplete)
	if err.Error() != "the copy is not complete: 2 left out" {
		t.Errorf("err = %v; want how many", err)
	}
	if want := (app.CopyReport{Copied: 2, Unreadable: 2, Bytes: int64(2 * len(testkit.PDF))}); report != want {
		t.Errorf("report = %+v, want %+v", report, want)
	}
	// u/old.pdf could be the good copy of what is damaged. Nobody must be told
	// that it is extra, because extra files are for deleting.
	if want := (map[string]app.CopyOutcome{"u/1.pdf": app.Copied, "u/2.pdf": app.Unreadable, "u/3.pdf": app.Copied, "objects/3f": app.Unreadable}); !maps.Equal(told, want) {
		t.Errorf("told %v, want %v", told, want)
	}
}

// Providers differ in how long a name can be, and a file that has no place on
// the other side is one that the bucket would lose.
func TestCopyToWhereSomeNamesDoNotFit(t *testing.T) {
	w, next := moving(t)
	next.MaxPath = 100
	long := "u/" + strings.Repeat("k", 100-len("Old Receipts/u/"))
	w.mustPut("receipts", "u/1.pdf", testkit.PDF)
	w.mustPut("receipts", long, testkit.PDF)
	w.mustPut("receipts", long+"k", testkit.PDF)

	told := map[string]app.CopyOutcome{}
	report, err := w.svc.CopyBucket(nobody, app.CopyInput{Bucket: "receipts", To: "next", Progress: func(file string, o app.CopyOutcome) { told[file] = o }})
	wantErr(t, err, app.ErrCopyIncomplete)
	if want := (app.CopyReport{Copied: 2, TooLong: 1, Bytes: int64(2 * len(testkit.PDF))}); report != want {
		t.Errorf("report = %+v, want %+v", report, want)
	}
	if want := (map[string]app.CopyOutcome{"u/1.pdf": app.Copied, long: app.Copied, long + "k": app.TooLong}); !maps.Equal(told, want) {
		t.Errorf("told %v, want %v", told, want)
	}
}

// Compressed bytes are no use to anybody who is not told that they are.
func TestCopyKeepsHowAFileIsEncoded(t *testing.T) {
	w, next := moving(t)
	path := domain.RawPath("Old Receipts/u/1.txt")
	if _, err := w.main.Put(nobody, ports.PutInput{Path: path, Body: reader(testkit.PDF), Size: int64(len(testkit.PDF)), MediaType: testkit.MediaType("text/plain"), Encoding: "gzip"}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.svc.CopyBucket(nobody, app.CopyInput{Bucket: "receipts", To: "next"}); err != nil {
		t.Fatal(err)
	}
	if got, err := next.Stat(nobody, path); err != nil || got.Encoding != "gzip" {
		t.Errorf("the copy = %+v, %v", got, err)
	}
}

// The other side's damage is mended by copying, or it is that side's failure.
func TestCopyAndDamageOnTheOtherSide(t *testing.T) {
	w, next := moving(t)
	w.mustPut("receipts", "u/1.pdf", testkit.PDF)
	next.Before = failAt("Stat", ports.ErrDamaged)
	if report, err := w.svc.CopyBucket(nobody, app.CopyInput{Bucket: "receipts", To: "next"}); err != nil || report.Copied != 1 {
		t.Errorf("a damaged copy from before: %+v, %v; want it copied again", report, err)
	}
	w.mustPut("receipts", "u/2.pdf", testkit.PDF)
	next.Before = failAt("Get", ports.ErrDamaged)
	report, err := w.svc.CopyBucket(nobody, app.CopyInput{Bucket: "receipts", To: "next"})
	if !errors.Is(err, ports.ErrDamaged) || errors.Is(err, app.ErrCopyIncomplete) || report.Unreadable != 0 {
		t.Errorf("a copy that is damaged when read back: %+v, %v", report, err)
	}
}

// What a backend sends is held to the size it said, or a file cut short would
// be copied short, and the copy would match it. A disk that fails on one file
// may have all the others.
func TestCopyGoesOnPastAFileThatCannotBeRead(t *testing.T) {
	for name, change := range map[string]func(io.Reader) io.Reader{
		"cut short":        func(r io.Reader) io.Reader { return io.LimitReader(r, 9) },
		"grown":            func(r io.Reader) io.Reader { return io.MultiReader(r, strings.NewReader("more")) },
		"fails on the way": func(r io.Reader) io.Reader { return io.MultiReader(io.LimitReader(r, 9), broken{}) },
	} {
		t.Run(name, func(t *testing.T) {
			w, next := moving(t)
			w.moveTo(app.Backend{Backend: vagueBackend{next}, Location: "memory:next"})
			w.mustPut("receipts", "u/1.pdf", testkit.PDF)
			w.mustPut("receipts", "u/2.pdf", testkit.PDF)
			w.main.WrapBody = func(body io.ReadCloser) io.ReadCloser {
				w.main.WrapBody = nil
				return io.NopCloser(change(body))
			}
			told := map[string]app.CopyOutcome{}
			report, err := w.svc.CopyBucket(nobody, app.CopyInput{Bucket: "receipts", To: "next", Progress: func(file string, o app.CopyOutcome) { told[file] = o }})
			wantErr(t, err, app.ErrCopyIncomplete)
			if want := (app.CopyReport{Copied: 1, Unreadable: 1, Bytes: int64(len(testkit.PDF))}); report != want {
				t.Errorf("report = %+v, want %+v", report, want)
			}
			if want := (map[string]app.CopyOutcome{"u/1.pdf": app.Unreadable, "u/2.pdf": app.Copied}); !maps.Equal(told, want) {
				t.Errorf("told %v, want %v", told, want)
			}
			if left := next.Paths(); !slices.Equal(left, []string{"Old Receipts/u/2.pdf"}) {
				t.Errorf("on the other side: %v", left)
			}
		})
	}
}

// Whoever stops the command has not damaged the file that it was at.
func TestCopyStopsWhenItIsToldTo(t *testing.T) {
	w, _ := moving(t)
	w.mustPut("receipts", "u/1.pdf", testkit.PDF)
	ctx, stop := context.WithCancel(nobody)
	w.main.WrapBody = func(io.ReadCloser) io.ReadCloser {
		return io.NopCloser(readerFunc(func([]byte) (int, error) { stop(); return 0, ctx.Err() }))
	}
	report, err := w.svc.CopyBucket(ctx, app.CopyInput{Bucket: "receipts", To: "next"})
	if !errors.Is(err, context.Canceled) || report.Unreadable != 0 {
		t.Errorf("report = %+v, %v", report, err)
	}
}

func TestCopyRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		in   app.CopyInput
		next string // where the new backend really is
		says string
	}{
		"no such bucket":                     {app.CopyInput{Bucket: "nothing", To: "next"}, "memory:next", "nothing"},
		"no such backend":                    {app.CopyInput{Bucket: "receipts", To: "nowhere"}, "memory:next", "nowhere"},
		"already there":                      {app.CopyInput{Bucket: "receipts", To: "main"}, "memory:next", "already on"},
		"over another bucket":                {app.CopyInput{Bucket: "receipts", To: "cdn"}, "memory:next", `"media"`}, // which is all of cdn
		"over another bucket, by a new name": {app.CopyInput{Bucket: "receipts", To: "next"}, "memory:cdn", `to memory:cdn/Old Receipts, which has files of bucket "media"`},
		"onto itself, by a new name":         {app.CopyInput{Bucket: "receipts", To: "next"}, "memory:main", `"receipts"`},
		"around another bucket":              {app.CopyInput{Bucket: "media", To: "next"}, "memory:main", `"avatars"`},
	} {
		t.Run(name, func(t *testing.T) {
			w, next := moving(t)
			w.moveTo(app.Backend{Backend: next, Location: tc.next})
			w.mustPut("receipts", "u/1.pdf", testkit.PDF)
			before := len(w.main.Calls())
			if _, err := w.svc.CopyBucket(nobody, tc.in); err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Errorf("err = %v, want %s", err, tc.says)
			}
			if len(w.main.Calls()) != before || len(w.cdn.Calls()) != 0 || len(next.Calls()) != 0 {
				t.Error("a backend was called")
			}
		})
	}
}

func TestCopyStopsAtAFailure(t *testing.T) {
	for name, tc := range map[string]struct {
		from, to string
	}{
		"listing the source":  {"List", ""},
		"opening the source":  {"Get", ""},
		"looking at the copy": {"", "Stat"},
		"writing the copy":    {"", "Put"},
		"reading the copy":    {"", "Get"},
		"listing the copies":  {"", "List"},
	} {
		t.Run(name, func(t *testing.T) {
			w, next := moving(t)
			w.mustPut("receipts", "u/1.pdf", testkit.PDF)
			w.main.Before, next.Before = failAt(tc.from, ports.ErrUnavailable), failAt(tc.to, ports.ErrUnavailable)
			_, err := w.svc.CopyBucket(nobody, app.CopyInput{Bucket: "receipts", To: "next"})
			wantErr(t, err, ports.ErrUnavailable)
		})
	}
}

// A backend that stores something other than what it was given is caught.
func TestCopyChecksWhatItWrote(t *testing.T) {
	w, next := moving(t)
	w.mustPut("receipts", "u/1.pdf", testkit.PDF)
	w.moveTo(app.Backend{Backend: &corruptingBackend{Memory: next}, Location: "memory:next"})
	_, err := w.svc.CopyBucket(nobody, app.CopyInput{Bucket: "receipts", To: "next"})
	wantErr(t, err, app.ErrCopyDiffers)

	w.moveTo(app.Backend{Backend: next, Location: "memory:next"})
	next.WrapBody = stops
	_, err = w.svc.CopyBucket(nobody, app.CopyInput{Bucket: "receipts", To: "next"})
	wantErr(t, err, ports.ErrUnavailable)
}

func TestCopyGoesThroughEveryPage(t *testing.T) {
	w, _ := moving(t)
	for i := range app.MaxListLimit + 1 {
		w.main.Set("Old Receipts/u/"+string(rune('a'+i%26))+testKeySuffix(i), testkit.PNG[:20], "image/png")
	}
	report, err := w.svc.CopyBucket(nobody, app.CopyInput{Bucket: "receipts", To: "next"})
	if err != nil || report.Copied != app.MaxListLimit+1 {
		t.Errorf("report = %+v, %v", report, err)
	}
}

func testKeySuffix(i int) string {
	return string([]byte{byte('0' + i/1000%10), byte('0' + i/100%10), byte('0' + i/10%10), byte('0' + i%10)})
}

// vagueBackend says no more about a failed write than that it failed.
type vagueBackend struct{ *testkit.Memory }

func (v vagueBackend) Put(ctx context.Context, in ports.PutInput) (domain.Blob, error) {
	b, err := v.Memory.Put(ctx, in)
	if err != nil {
		err = ports.ErrUnavailable
	}
	return b, err
}

// silentBackend stores a file, and its answer is lost on the way.
type silentBackend struct{ *testkit.Memory }

func (s *silentBackend) Put(ctx context.Context, in ports.PutInput) (domain.Blob, error) {
	_, err := s.Memory.Put(ctx, in)
	return domain.Blob{}, errors.Join(err, ports.ErrUnavailable)
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// timedBackend expects that whoever deletes something has a limit.
type timedBackend struct {
	*testkit.Memory
	t *testing.T
}

func (b *timedBackend) Delete(ctx context.Context, p domain.Path) error {
	if _, limited := ctx.Deadline(); !limited {
		b.t.Error("Delete was called without a time limit")
	}
	return b.Memory.Delete(ctx, p)
}

type corruptingBackend struct{ *testkit.Memory }

func (c *corruptingBackend) Put(ctx context.Context, in ports.PutInput) (domain.Blob, error) {
	data, err := io.ReadAll(in.Body)
	if err != nil {
		return domain.Blob{}, err
	}
	data[len(data)-1] ^= 1
	in.Body = bytes.NewReader(data)
	return c.Memory.Put(ctx, in)
}

// stops makes a file one whose bytes stop coming.
func stops(body io.ReadCloser) io.ReadCloser {
	return io.NopCloser(io.MultiReader(io.LimitReader(body, 3), broken{}))
}
