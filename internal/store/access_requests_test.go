package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
)

func seedAccessRequests(t *testing.T, s Store) CatalogConfiguration {
	t.Helper()
	ctx := context.Background()
	for _, role := range []string{"admin", "user"} {
		if err := s.Roles().Create(ctx, &Role{ID: role, Name: role}); err != nil {
			t.Fatal(err)
		}
	}
	for _, u := range []*User{{ID: "a", Username: "a", RoleID: "admin", Status: "active"}, {ID: "u", Username: "u", RoleID: "user", Status: "active"}, {ID: "other", Username: "other", RoleID: "user", Status: "active"}} {
		if err := s.Users().Create(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"hidden-target", "public-internal-id"} {
		if err := s.Clusters().Create(ctx, &Cluster{ID: id, Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	c, err := s.AccessCatalog().Put(ctx, "public-internal-id", "a", 0, CatalogConfiguration{Enabled: true, PublicCatalogEntry: PublicCatalogEntry{Name: "Public name"}})
	if err != nil {
		t.Fatal(err)
	}
	return c
}
func requestInput() AccessRequestInput {
	return AccessRequestInput{ClusterName: "handwritten", Namespace: "orders", Capabilities: []string{"diagnose"}, DurationDays: 7, Reason: "investigate service"}
}

func runAccessRequests(t *testing.T, s Store) {
	t.Helper()
	ctx := context.Background()
	entry := seedAccessRequests(t, s)
	requests := s.AccessRequests()
	in := requestInput()
	in.ClusterName = "hidden-target"
	r, err := requests.Submit(ctx, "u", "request-key-one", in)
	if err != nil || r.Status != RequestPendingLocation || r.ClusterID != "" {
		t.Fatalf("handwritten: %+v %v", r, err)
	}
	duplicate, err := requests.Submit(ctx, "u", "request-key-one", in)
	if err != nil || duplicate.ID != r.ID || duplicate.Version != 1 {
		t.Fatalf("duplicate: %+v %v", duplicate, err)
	}
	in.ClusterName = "does-not-exist"
	if _, err = requests.Submit(ctx, "u", "request-key-one", in); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("key conflict: %v", err)
	}
	unknown, err := requests.Submit(ctx, "u", "request-key-two", in)
	if err != nil || unknown.Status != r.Status || unknown.Timeline[0].Note != r.Timeline[0].Note {
		t.Fatalf("existence distinction: %+v %v", unknown, err)
	}
	if _, err = requests.GetOwn(ctx, "other", r.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-owner: %v", err)
	}
	if _, err = requests.ActOwn(ctx, "other", r.ID, AccessRequestAction{Action: "withdraw", ExpectedVersion: 1}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-owner mutate: %v", err)
	}
	if _, err = requests.Submit(ctx, "a", "admin-cannot-apply", in); !errors.Is(err, ErrAccessRequestForbidden) {
		t.Fatalf("admin apply: %v", err)
	}
	in = requestInput()
	in.EntryID = entry.EntryID
	in.CatalogVersion = entry.Version
	public, err := requests.Submit(ctx, "u", "request-key-three", in)
	if err != nil || public.Status != RequestPendingReview || public.ClusterID != "public-internal-id" || public.Target.Name != "Public name" {
		t.Fatalf("catalog binding: %+v %v", public, err)
	}
	encoded, _ := json.Marshal(public)
	if strings.Contains(string(encoded), "public-internal-id") || strings.Contains(string(encoded), "applicantId") {
		t.Fatalf("internal identity leaked: %s", encoded)
	}
	in.CatalogVersion++
	if _, err = requests.Submit(ctx, "u", "stale-catalog-key", in); !errors.Is(err, ErrConcurrentUpdate) {
		t.Fatalf("stale catalog: %v", err)
	}
	withdrawn, err := requests.ActOwn(ctx, "u", public.ID, AccessRequestAction{Action: "withdraw", ExpectedVersion: 1})
	if err != nil || withdrawn.Status != RequestWithdrawn || len(withdrawn.Timeline) != 2 {
		t.Fatalf("withdraw: %+v %v", withdrawn, err)
	}
	if _, err = requests.ActOwn(ctx, "u", public.ID, AccessRequestAction{Action: "withdraw", ExpectedVersion: 1}); !errors.Is(err, ErrConcurrentUpdate) {
		t.Fatalf("stale withdraw: %v", err)
	}
	in = requestInput()
	in.ClusterName = ""
	in.Application = "payment"
	in.Namespace = ""
	updated, err := requests.ActOwn(ctx, "u", r.ID, AccessRequestAction{Action: "supplement", ExpectedVersion: 1, Input: &in})
	if err != nil || updated.Version != 2 || updated.Status != RequestPendingLocation {
		t.Fatalf("supplement: %+v %v", updated, err)
	}
	if _, err = requests.ActOwn(ctx, "u", r.ID, AccessRequestAction{Action: "confirm", ExpectedVersion: 2}); !errors.Is(err, ErrConcurrentUpdate) {
		t.Fatalf("unresolved confirmation: %v", err)
	}
	list, err := requests.ListOwn(ctx, "u", 0, 20)
	if err != nil || len(list) != 3 {
		t.Fatalf("own list: %d %v", len(list), err)
	}
}

func TestAccessRequestsSQLite(t *testing.T) { runAccessRequests(t, newTestStore(t)) }
func TestAccessRequestsMySQL(t *testing.T) {
	s := openMySQLIsolated(t)
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	runAccessRequests(t, s)
}

func TestAccessRequestConcurrency(t *testing.T) {
	s := newTestStore(t)
	seedAccessRequests(t, s)
	ctx := context.Background()
	requests := s.AccessRequests()
	var wg sync.WaitGroup
	ids := make(chan string, 2)
	errs := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := requests.Submit(ctx, "u", "concurrent-key", requestInput())
			ids <- r.ID
			errs <- err
		}()
	}
	wg.Wait()
	close(ids)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	id := <-ids
	if other := <-ids; id != other {
		t.Fatalf("duplicate request: %s %s", id, other)
	}
	results := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := requests.ActOwn(ctx, "u", id, AccessRequestAction{Action: "withdraw", ExpectedVersion: 1})
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	success, conflict := 0, 0
	for err := range results {
		if err == nil {
			success++
		} else if errors.Is(err, ErrConcurrentUpdate) {
			conflict++
		} else {
			t.Fatal(err)
		}
	}
	if success != 1 || conflict != 1 {
		t.Fatalf("CAS: success=%d conflict=%d", success, conflict)
	}
}

func TestAccessRequestValidationAndLimits(t *testing.T) {
	s := newTestStore(t)
	seedAccessRequests(t, s)
	ctx := context.Background()
	for _, mutate := range []func(*AccessRequestInput){func(in *AccessRequestInput) { in.Capabilities = []string{"destroy"} }, func(in *AccessRequestInput) { in.Namespace = "*" }, func(in *AccessRequestInput) { in.Reason = " " }, func(in *AccessRequestInput) { in.DurationDays = 31 }, func(in *AccessRequestInput) { in.EntryID = "forged" }, func(in *AccessRequestInput) { in.Capabilities = []string{"exec", "shell"} }} {
		in := requestInput()
		mutate(&in)
		if _, err := s.AccessRequests().Submit(ctx, "u", "invalid-key", in); !errors.Is(err, ErrInvalidAccessRequest) {
			t.Fatalf("accepted invalid: %v", err)
		}
	}
	for i := range 5 {
		in := requestInput()
		in.Reason = "token=private-sentinel-value"
		r, err := s.AccessRequests().Submit(ctx, "u", "limited-key-"+string(rune('a'+i)), in)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(r.Input.Reason, "private-sentinel-value") {
			t.Fatal("sensitive reason persisted")
		}
	}
	if _, err := s.AccessRequests().Submit(ctx, "u", "limited-key-extra", requestInput()); !errors.Is(err, ErrAccessRequestLimit) {
		t.Fatalf("rate limit: %v", err)
	}
}

func TestAccessRequestAuditRollback(t *testing.T) {
	s := newTestStore(t)
	seedAccessRequests(t, s)
	ctx := context.Background()
	db := s.(*dbStore).db
	if _, err := db.Exec(`CREATE TRIGGER fail_request_audit BEFORE INSERT ON audit_events BEGIN SELECT RAISE(ABORT, 'audit unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AccessRequests().Submit(ctx, "u", "rollback-key", requestInput()); err == nil {
		t.Fatal("accepted despite audit failure")
	}
	for _, table := range []string{"access_requests", "access_request_events"} {
		var count int
		if err := db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("%s not rolled back: %d %v", table, count, err)
		}
	}
}
