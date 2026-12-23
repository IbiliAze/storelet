package app_test

import (
	"strings"
	"testing"

	"github.com/IbiliAze/storelet/internal/app"
	"github.com/IbiliAze/storelet/internal/ports"
	"github.com/IbiliAze/storelet/internal/testkit"
)

func TestNewPolicyRefusesMistakes(t *testing.T) {
	buckets := []app.Bucket{{Name: testkit.Bucket("avatars")}}
	for name, tc := range map[string]struct {
		spec app.RuleSpec
		want string
	}{
		"no client":           {app.RuleSpec{Bucket: "avatars", Actions: []string{"read"}}, "client"},
		"unknown bucket":      {app.RuleSpec{Client: "web", Bucket: "avatar", Actions: []string{"read"}}, `"avatar"`},
		"unknown action":      {app.RuleSpec{Client: "web", Bucket: "avatars", Actions: []string{"fly"}}, `"fly"`},
		"no actions":          {app.RuleSpec{Client: "web", Bucket: "avatars"}, "actions"},
		"bad prefix":          {app.RuleSpec{Client: "web", Bucket: "avatars", Prefix: "../", Actions: []string{"read"}}, "prefix"},
		"prefix not a folder": {app.RuleSpec{Client: "web", Bucket: "avatars", Prefix: "u4", Actions: []string{"read"}}, `"u4/"`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := app.NewPolicy([]app.RuleSpec{tc.spec}, buckets)
			if err == nil || !strings.Contains(err.Error(), tc.want) || tc.spec.Client != "" && !strings.HasPrefix(err.Error(), `client "web": `) {
				t.Errorf("err = %v, want one that mentions %s, and whose rule it is", err, tc.want)
			}
		})
	}
}

func TestNewPolicySaysAllThatIsWrong(t *testing.T) {
	policy, err := app.NewPolicy([]app.RuleSpec{
		{Client: "web", Bucket: "avatar", Prefix: "u", Actions: []string{"fly", "read", "swim"}},
		{Bucket: "avatars"},
		{Client: "billing", Bucket: "avatars", Prefix: "../"},
		{Client: "good", Bucket: "avatars", Actions: []string{"read"}},
	}, []app.Bucket{{Name: testkit.Bucket("avatars")}})
	const want = `client "web": there is no bucket "avatar"
client "web": prefix "u" must end with a slash: "u/"
client "web": unknown action "fly"; use read, write, delete or list
client "web": unknown action "swim"; use read, write, delete or list
a rule has no client
client "billing": invalid prefix: "../"
client "billing": the rule for bucket "avatars" has no actions`
	if err == nil || err.Error() != want {
		t.Errorf("err = %v\nwant  %s", err, want)
	}
	if policy != nil {
		t.Errorf("there is a policy all the same: %v", policy)
	}
}

// Who may do what, seen from outside through one harmless call per action.
func TestWhoMayDoWhat(t *testing.T) {
	const key = "u/1.png"
	type call func(w *world, client, bucket, key string) error
	calls := map[string]call{
		"read": func(w *world, c, b, k string) error {
			_, err := w.svc.Stat(as(c), b, k)
			return err
		},
		"write": func(w *world, c, b, k string) error {
			_, err := w.put(as(c), b, k, testkit.PNG, "")
			return err
		},
		"delete": func(w *world, c, b, k string) error { return w.svc.Delete(as(c), b, k) },
		"list": func(w *world, c, b, k string) error {
			_, err := w.svc.List(as(c), app.ListInput{Bucket: b, Prefix: k[:2]})
			return err
		},
	}
	tests := []struct {
		name, client, bucket, key, action string
		want                              error
	}{
		{"a rule for the whole bucket", "web", "avatars", key, "delete", nil},
		{"a rule for a folder, inside it", "web", "receipts", key, "write", nil},
		{"a rule for a folder, outside it", "web", "receipts", "v/1.png", "write", app.ErrForbidden},
		{"listing outside the folder", "web", "receipts", "v/1.png", "list", app.ErrForbidden},
		{"an action the rule leaves out", "viewer", "avatars", key, "write", app.ErrForbidden},
		{"listing is its own action", "viewer", "avatars", key, "list", app.ErrForbidden},
		{"a public bucket is not a writable one", "stranger", "avatars", key, "write", app.ErrForbidden},
		{"no rule for a private bucket", "viewer", "receipts", key, "read", app.ErrBucketNotFound},
		{"a bucket that does not exist", "viewer", "nothing", key, "read", app.ErrBucketNotFound},
		{"a name no bucket could have", "viewer", "No/Such", key, "read", app.ErrBucketNotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			w.main.Set("avatars/"+key, testkit.PNG, "image/png")
			w.main.Set("Old Receipts/"+key, testkit.PNG, "image/png")
			before := len(w.main.Calls())

			err := calls[tc.action](w, tc.client, tc.bucket, tc.key)
			if tc.want == nil {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			wantErr(t, err, tc.want)
			if len(w.main.Calls()) != before {
				t.Error("a refused call reached the backend")
			}
			target := tc.key
			if tc.action == "list" {
				target = tc.key[:2]
			}
			w.wantAudit(ports.AuditEntry{Client: tc.client, Action: tc.action, Bucket: tc.bucket, Target: target,
				Decision: "deny", Outcome: app.Code(tc.want)})
		})
	}
}

// NewPolicy refuses a rule for a bucket that is not there. Should one get past
// it, there is still nothing that it lets anybody do.
func TestARuleForABucketThatIsNotThere(t *testing.T) {
	clock := testkit.NewClock()
	d := deps(t, clock, testkit.NewMemory(clock), testkit.NewMemory(clock), &testkit.Audit{})
	policy, err := app.NewPolicy([]app.RuleSpec{{Client: "web", Bucket: "gone", Actions: []string{"read"}}}, []app.Bucket{{Name: testkit.Bucket("gone")}})
	if err != nil {
		t.Fatal(err)
	}
	d.Policy = policy
	svc, err := app.New(d)
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.Stat(as("web"), "gone", "u/1.png")
	wantErr(t, err, app.ErrBucketNotFound)
}

// A private bucket and a missing one must be impossible to tell apart.
func TestAPrivateBucketLooksMissing(t *testing.T) {
	w := newWorld(t)
	_, private := w.svc.Stat(as("viewer"), "receipts", "u/1.png")
	_, missing := w.svc.Stat(as("viewer"), "nothing", "u/1.png")
	if private.Error() != missing.Error() {
		t.Errorf("private: %q, missing: %q", private, missing)
	}

	_, private = w.svc.Stat(nobody, "receipts", "u/1.png")
	_, missing = w.svc.Stat(nobody, "nothing", "u/1.png")
	wantErr(t, private, app.ErrUnauthenticated)
	if private.Error() != missing.Error() {
		t.Errorf("signed out: private: %q, missing: %q", private, missing)
	}
}

func TestSignedOutMayOnlyReadPublicBuckets(t *testing.T) {
	w := newWorld(t)
	w.mustPut("avatars", "a.png", testkit.PNG)
	if _, err := w.svc.Stat(nobody, "avatars", "a.png"); err != nil {
		t.Errorf("reading a public bucket: %v", err)
	}
	_, err := w.put(nobody, "avatars", "b.png", testkit.PNG, "")
	wantErr(t, err, app.ErrUnauthenticated)
	_, err = w.svc.List(nobody, app.ListInput{Bucket: "avatars"})
	wantErr(t, err, app.ErrUnauthenticated)
}

func TestTheAuditRecordSaysHowItWent(t *testing.T) {
	w := newWorld(t)
	w.mustPut("receipts", "u/1.png", testkit.PNG)
	_, _ = w.svc.Stat(as("web"), "receipts", "u/2.png")
	w.wantAudit(
		ports.AuditEntry{Client: "web", Action: "write", Bucket: "receipts", Target: "u/1.png", Decision: "allow", Outcome: "ok"},
		ports.AuditEntry{Client: "web", Action: "read", Bucket: "receipts", Target: "u/2.png", Decision: "allow", Outcome: "not_found"},
	)
}
