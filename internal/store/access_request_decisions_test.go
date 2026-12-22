package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func runRequestApprovals(t *testing.T, s Store) {
	t.Helper()
	ctx := context.Background()
	entry := seedAccessRequests(t, s)
	requests := s.AccessRequests()
	r, err := requests.Submit(ctx, "u", "locate-request-key", requestInput())
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := requests.Decide(ctx, "a", r.ID, "resolve-key", RequestDecision{Action: "resolve", ExpectedVersion: 1, ClusterID: "hidden-target", PublicName: "Allowed public target", Namespace: "orders", Note: "请核对目标"})
	if err != nil || resolved.Request.Status != RequestPendingConfirmation {
		t.Fatalf("resolve: %+v %v", resolved, err)
	}
	visible, err := requests.GetOwn(ctx, "u", r.ID)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(visible)
	if strings.Contains(string(raw), "hidden-target") {
		t.Fatalf("pending binding leaked: %s", raw)
	}
	approve := RequestDecision{Action: "approve", ExpectedVersion: 2, Capabilities: []string{"diagnose"}, DurationDays: 7, Note: "批准诊断"}
	if _, err = requests.Decide(ctx, "a", r.ID, "approve-too-early", approve); !errors.Is(err, ErrConcurrentUpdate) {
		t.Fatalf("approval before confirmation: %v", err)
	}
	if _, err = requests.ActOwn(ctx, "u", r.ID, AccessRequestAction{Action: "confirm", ExpectedVersion: 1}); !errors.Is(err, ErrConcurrentUpdate) {
		t.Fatalf("stale confirm: %v", err)
	}
	if _, err = requests.ActOwn(ctx, "u", r.ID, AccessRequestAction{Action: "confirm", ExpectedVersion: 2}); err != nil {
		t.Fatal(err)
	}
	approve.ExpectedVersion = 3
	approved, err := requests.Decide(ctx, "a", r.ID, "approval-key", approve)
	if err != nil || approved.Request.Status != RequestApproved || approved.Request.Approval == nil {
		t.Fatalf("approve: %+v %v", approved, err)
	}
	if _, err = requests.Decide(ctx, "a", r.ID, "approval-key", approve); err != nil {
		t.Fatalf("decision replay: %v", err)
	}
	approve.Note = "different"
	if _, err = requests.Decide(ctx, "a", r.ID, "approval-key", approve); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("decision key conflict: %v", err)
	}
	grants, err := s.AuthzGrants().ListByPrincipal(ctx, "user", "u")
	if err != nil || len(grants) != 1 {
		t.Fatalf("grant duplicated: %d %v", len(grants), err)
	}
	if grants[0].Permissions != `["read","logs"]` || grants[0].ClusterID != "hidden-target" {
		t.Fatalf("wrong grant: %+v", grants[0])
	}
	notices, err := requests.Notifications(ctx, "u")
	if err != nil || len(notices) != 2 {
		t.Fatalf("notifications: %v %v", notices, err)
	}
	otherNotices, err := requests.Notifications(ctx, "other")
	if err != nil || len(otherNotices) != 0 {
		t.Fatalf("notification leak: %v %v", otherNotices, err)
	}
	// A short old read grant does not cover a seven-day approval; a longer logs
	// grant does. Approval adds read only and never edits either old source.
	two := time.Now().UTC().Add(2 * 24 * time.Hour)
	eight := time.Now().UTC().Add(8 * 24 * time.Hour)
	for _, g := range []*AuthzGrant{
		{ID: "short-read", PrincipalType: "user", PrincipalID: "u", ClusterID: "public-internal-id", ScopeType: "namespace", ResourceProfile: "builtin_namespaced", Namespaces: `["orders"]`, Permissions: `["read"]`, ExpiresAt: &two},
		{ID: "long-logs", PrincipalType: "user", PrincipalID: "u", ClusterID: "public-internal-id", ScopeType: "namespace", ResourceProfile: "builtin_namespaced", Namespaces: `["orders"]`, Permissions: `["logs"]`, ExpiresAt: &eight},
	} {
		if err = s.AuthzGrants().Create(ctx, g); err != nil {
			t.Fatal(err)
		}
	}
	in := requestInput()
	in.EntryID = entry.EntryID
	in.CatalogVersion = entry.Version
	persistedRead, err := s.AuthzGrants().Get(ctx, "short-read")
	if err != nil {
		t.Fatal(err)
	}
	two = *persistedRead.ExpiresAt
	gap, err := requests.Submit(ctx, "u", "gap-request-key", in)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = requests.Decide(ctx, "a", gap.ID, "gap-approval-key", RequestDecision{Action: "approve", ExpectedVersion: 1, Capabilities: []string{"diagnose"}, DurationDays: 7, Note: "补足全期"}); err != nil {
		t.Fatal(err)
	}
	grants, err = s.AuthzGrants().ListByPrincipal(ctx, "user", "u")
	if err != nil || len(grants) != 4 {
		t.Fatalf("gap grants: %d %v", len(grants), err)
	}
	for _, g := range grants {
		if g.ID == "short-read" && !g.ExpiresAt.Equal(two) {
			t.Fatal("old grant extended")
		}
		if g.ClusterID == "public-internal-id" && g.ID != "short-read" && g.ID != "long-logs" && g.Permissions != `["read"]` {
			t.Fatalf("unexpected added actions: %+v", g)
		}
	}
	in.DurationDays = 1
	full, err := requests.Submit(ctx, "u", "covered-request-key", in)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = requests.Decide(ctx, "a", full.ID, "covered-approval-key", RequestDecision{Action: "approve", ExpectedVersion: 1, Capabilities: []string{"diagnose"}, DurationDays: 1, Note: "关联已有覆盖"}); err != nil {
		t.Fatal(err)
	}
	grants, err = s.AuthzGrants().ListByPrincipal(ctx, "user", "u")
	if err != nil || len(grants) != 4 {
		t.Fatalf("fully covered created grant: %d %v", len(grants), err)
	}
}

func TestAccessRequestIdentitySnapshotSQLite(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	seedAccessRequests(t, s)
	u, err := s.Users().Get(ctx, "u")
	if err != nil {
		t.Fatal(err)
	}
	u.DisplayName = "张三"
	if err = s.Users().Update(ctx, u); err != nil {
		t.Fatal(err)
	}
	requests := s.AccessRequests()
	r, err := requests.Submit(ctx, "u", "identity-snapshot-key", requestInput())
	if err != nil {
		t.Fatal(err)
	}
	if r.Applicant == nil || r.Applicant.Username != "u" || r.Applicant.DisplayName != "张三" || r.Applicant.Source != UserSourceLocal {
		t.Fatalf("applicant snapshot: %+v", r.Applicant)
	}
	if len(r.Timeline) != 1 || r.Timeline[0].Actor == nil || r.Timeline[0].Actor.Username != "u" {
		t.Fatalf("timeline actor snapshot: %+v", r.Timeline)
	}
	queue, err := requests.ReviewQueue(ctx, "a", 0, 20)
	if err != nil || len(queue) != 1 || queue[0].Request.Applicant == nil || queue[0].ApplicantSnapshotMissing {
		t.Fatalf("queue identity: %+v %v", queue, err)
	}

	// 旧记录没有申请时快照：管理端回填当前账号信息并明确标记。
	db := s.(*dbStore)
	var raw map[string]any
	var data string
	if err = db.db.QueryRowContext(ctx, "SELECT data FROM access_requests WHERE id=?", r.ID).Scan(&data); err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal([]byte(data), &raw); err != nil {
		t.Fatal(err)
	}
	delete(raw, "applicant")
	payload, _ := json.Marshal(raw)
	if _, err = db.db.ExecContext(ctx, "UPDATE access_requests SET data=? WHERE id=?", string(payload), r.ID); err != nil {
		t.Fatal(err)
	}
	old, err := requests.ReviewDetail(ctx, "a", r.ID)
	if err != nil || !old.ApplicantSnapshotMissing || old.CurrentApplicant == nil || old.CurrentApplicant.DisplayName != "张三" {
		t.Fatalf("legacy identity fallback: %+v %v", old, err)
	}
}

func TestAccessRequestSearchSQLite(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	entry := seedAccessRequests(t, s)
	requests := s.AccessRequests()
	in := requestInput()
	in.EntryID = entry.EntryID
	in.CatalogVersion = entry.Version
	in.ClusterName = ""
	r, err := requests.Submit(ctx, "u", "search-request-key", in)
	if err != nil {
		t.Fatal(err)
	}
	queue, err := requests.ReviewQueue(ctx, "a", 0, 20)
	if err != nil || len(queue) != 1 {
		t.Fatalf("queue before approval: %+v %v", queue, err)
	}
	if _, err = requests.Decide(ctx, "a", r.ID, "search-approve-key", RequestDecision{Action: "approve", ExpectedVersion: 1, Capabilities: []string{"diagnose"}, DurationDays: 7, Note: "批准"}); err != nil {
		t.Fatal(err)
	}
	queue, err = requests.ReviewQueue(ctx, "a", 0, 20)
	if err != nil || len(queue) != 0 {
		t.Fatalf("approved request still in queue: %+v %v", queue, err)
	}
	all, err := requests.Search(ctx, "a", AccessRequestSearch{Limit: 20})
	if err != nil || len(all) != 1 || all[0].Request.Status != RequestApproved {
		t.Fatalf("history all: %+v %v", all, err)
	}
	byStatus, err := requests.Search(ctx, "a", AccessRequestSearch{Status: RequestPendingReview, Limit: 20})
	if err != nil || len(byStatus) != 0 {
		t.Fatalf("history status filter: %+v %v", byStatus, err)
	}
	for _, query := range []string{"orders", "u", "Public name"} {
		found, e := requests.Search(ctx, "a", AccessRequestSearch{Query: query, Limit: 20})
		if e != nil || len(found) != 1 {
			t.Fatalf("history query %q: %+v %v", query, found, e)
		}
	}
	own, err := requests.Search(ctx, "u", AccessRequestSearch{Limit: 20})
	if err != nil || len(own) != 0 {
		t.Fatalf("self history leaked: %+v %v", own, err)
	}
	if _, err = requests.Search(ctx, "a", AccessRequestSearch{Status: "unknown", Limit: 20}); !errors.Is(err, ErrInvalidAccessRequest) {
		t.Fatalf("unknown status accepted: %v", err)
	}
}

func TestRequestApprovalsSQLite(t *testing.T) { runRequestApprovals(t, newTestStore(t)) }

func TestLongTermAccessRequestSQLite(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	entry := seedAccessRequests(t, s)
	requests := s.AccessRequests()
	in := requestInput()
	in.EntryID = entry.EntryID
	in.CatalogVersion = entry.Version
	in.ClusterName = ""
	in.LongTerm = true
	in.DurationDays = 0
	r, err := requests.Submit(ctx, "u", "long-term-request-key", in)
	if err != nil || r.Status != RequestPendingReview || !r.Input.LongTerm {
		t.Fatalf("long-term submit: %+v %v", r, err)
	}
	approved, err := requests.Decide(ctx, "a", r.ID, "long-term-approve-key", RequestDecision{Action: "approve", ExpectedVersion: 1, Capabilities: []string{"diagnose"}, LongTerm: true, Note: "长期批准"})
	if err != nil {
		t.Fatal(err)
	}
	if approved.Request.Approval == nil || !approved.Request.Approval.LongTerm || approved.Request.Approval.ExpiresAt != nil {
		t.Fatalf("approval not long term: %+v", approved.Request.Approval)
	}
	grants, err := s.AuthzGrants().ListByPrincipal(ctx, "user", "u")
	if err != nil || len(grants) != 1 || grants[0].ExpiresAt != nil {
		t.Fatalf("long-term grant has expiry: %+v %v", grants, err)
	}

	limited := requestInput()
	limited.EntryID = entry.EntryID
	limited.CatalogVersion = entry.Version
	limited.ClusterName = ""
	r2, err := requests.Submit(ctx, "u", "limited-request-key", limited)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = requests.Decide(ctx, "a", r2.ID, "limited-long-term-key", RequestDecision{Action: "approve", ExpectedVersion: 1, Capabilities: []string{"diagnose"}, LongTerm: true, Note: "越权长期"}); !errors.Is(err, ErrInvalidAccessRequest) {
		t.Fatalf("limited request approved long term: %v", err)
	}
	invalid := in
	invalid.DurationDays = 7
	if _, err = requests.Submit(ctx, "u", "long-term-with-days", invalid); !errors.Is(err, ErrInvalidAccessRequest) {
		t.Fatalf("long-term with days accepted: %v", err)
	}
}
func TestRequestApprovalsMySQL(t *testing.T) {
	s := openMySQLIsolated(t)
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	runRequestApprovals(t, s)
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatalf("repeat migration with existing requests: %v", err)
	}
	grants, err := s.AuthzGrants().ListByPrincipal(context.Background(), "user", "u")
	if err != nil || len(grants) != 4 {
		t.Fatalf("repeat migration changed grants: %d %v", len(grants), err)
	}
}

func TestRequestDelegatedApprovalAndRevocation(t *testing.T) {
	runRequestDelegatedApproval(t, newTestStore(t))
}
func TestRequestDelegatedApprovalMySQL(t *testing.T) {
	s := openMySQLIsolated(t)
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	runRequestDelegatedApproval(t, s)
}
func runRequestDelegatedApproval(t *testing.T, s Store) {
	entry := seedAccessRequests(t, s)
	ctx := context.Background()
	requests := s.AccessRequests()
	in := requestInput()
	in.EntryID = entry.EntryID
	in.CatalogVersion = entry.Version
	r, err := requests.Submit(ctx, "u", "delegated-request", in)
	if err != nil {
		t.Fatal(err)
	}
	q, err := requests.ReviewQueue(ctx, "other", 0, 20)
	if err != nil || len(q) != 0 {
		t.Fatalf("unauthorized queue: %v %v", q, err)
	}
	expiry := time.Now().Add(12 * time.Hour)
	if err = s.ClusterRoleBindings().Put(ctx, "other", "a", 0, []ClusterRoleBinding{{ID: "delegation-parent", ClusterID: "public-internal-id", ExpiresAt: &expiry, Delegation: &DelegationPolicy{Namespaces: []string{"orders"}, Actions: []string{"read", "logs"}, MaxDays: 7}}}, nil); err != nil {
		t.Fatal(err)
	}
	q, err = requests.ReviewQueue(ctx, "other", 0, 20)
	if err != nil || len(q) != 1 {
		t.Fatalf("delegated queue: %v %v", q, err)
	}
	if err = s.ClusterRoleBindings().Put(ctx, "u", "a", 0, []ClusterRoleBinding{{ID: "recipient-admin", ClusterID: "public-internal-id"}}, nil); err != nil {
		t.Fatal(err)
	}
	q, err = requests.ReviewQueue(ctx, "other", 0, 20)
	if err != nil || len(q) != 0 {
		t.Fatalf("peer administrator should route to platform: %v %v", q, err)
	}
	if err = s.ClusterRoleBindings().Put(ctx, "u", "a", 1, nil, []string{"recipient-admin"}); err != nil {
		t.Fatal(err)
	}
	if _, err = requests.ReviewDetail(ctx, "u", r.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("self review: %v", err)
	}
	decision := RequestDecision{Action: "approve", ExpectedVersion: 1, Capabilities: []string{"diagnose"}, DurationDays: 7, Note: "委派批准"}
	if _, err = requests.Decide(ctx, "other", r.ID, "delegated-approval", decision); err != nil {
		t.Fatal(err)
	}
	g, err := s.ClusterDelegations().Effective(ctx, "u", "public-internal-id", time.Now())
	if err != nil || len(g) != 1 || g[0].ParentBindingID != "delegation-parent" {
		t.Fatalf("wrong source: %+v %v", g, err)
	}
	parents, err := s.ClusterRoleBindings().List(ctx, "other")
	if err != nil || len(parents) != 1 {
		t.Fatalf("parent lookup: %v %v", parents, err)
	}
	if !g[0].ExpiresAt.Equal(*parents[0].ExpiresAt) {
		t.Fatal("approval was not capped by the remaining parent lifetime")
	}
	if err = s.ClusterRoleBindings().Put(ctx, "other", "a", 1, nil, []string{"delegation-parent"}); err != nil {
		t.Fatal(err)
	}
	g, err = s.ClusterDelegations().Effective(ctx, "u", "public-internal-id", time.Now())
	if err != nil || len(g) != 0 {
		t.Fatalf("revoked parent still effective: %+v %v", g, err)
	}
	if _, err = requests.ReviewDetail(ctx, "other", r.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("lost reviewer retained visibility: %v", err)
	}
	if _, err = requests.Decide(ctx, "other", r.ID, "delegated-approval", decision); !errors.Is(err, ErrNotFound) {
		t.Fatalf("lost reviewer replay: %v", err)
	}
	stored, err := requests.GetOwn(ctx, "u", r.ID)
	if err != nil || stored.Status != RequestApproved {
		t.Fatalf("decision changed on revocation: %+v %v", stored, err)
	}
}

func TestRequestApprovalAuditRollback(t *testing.T) {
	runRequestApprovalAuditRollback(t, newTestStore(t))
}
func TestRequestApprovalAuditRollbackMySQL(t *testing.T) {
	s := openMySQLIsolated(t)
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	runRequestApprovalAuditRollback(t, s)
}
func runRequestApprovalAuditRollback(t *testing.T, s Store) {
	entry := seedAccessRequests(t, s)
	ctx := context.Background()
	in := requestInput()
	in.EntryID = entry.EntryID
	in.CatalogVersion = entry.Version
	r, err := s.AccessRequests().Submit(ctx, "u", "audit-approval-key", in)
	if err != nil {
		t.Fatal(err)
	}
	db := s.(*dbStore).db
	trigger := `CREATE TRIGGER fail_approval_audit BEFORE INSERT ON audit_events WHEN NEW.action='access_request.approve' BEGIN SELECT RAISE(ABORT, 'audit unavailable'); END`
	if s.(*dbStore).dialect.name() == "mysql" {
		trigger = `CREATE TRIGGER fail_approval_audit BEFORE INSERT ON audit_events FOR EACH ROW BEGIN IF NEW.action='access_request.approve' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='audit unavailable'; END IF; END`
	}
	if _, err = db.Exec(trigger); err != nil {
		t.Fatal(err)
	}
	if _, err = s.AccessRequests().Decide(ctx, "a", r.ID, "audit-decision-key", RequestDecision{Action: "approve", ExpectedVersion: 1, Capabilities: []string{"diagnose"}, DurationDays: 7, Note: "approve"}); err == nil {
		t.Fatal("approved without audit")
	}
	for _, table := range []string{"authz_grants", "access_request_grants", "access_request_decisions", "access_notifications"} {
		var n int
		if err = db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil || n != 0 {
			t.Fatalf("partial %s: %d %v", table, n, err)
		}
	}
	current, err := s.AccessRequests().GetOwn(ctx, "u", r.ID)
	if err != nil || current.Version != 1 || current.Status != RequestPendingReview || len(current.Timeline) != 1 {
		t.Fatalf("partial decision: %+v %v", current, err)
	}
}

func TestInactiveApplicantCannotBeApprovedButCanBeRejected(t *testing.T) {
	s := newTestStore(t)
	entry := seedAccessRequests(t, s)
	ctx := context.Background()
	in := requestInput()
	in.EntryID = entry.EntryID
	in.CatalogVersion = entry.Version
	r, err := s.AccessRequests().Submit(ctx, "u", "inactive-request-key", in)
	if err != nil {
		t.Fatal(err)
	}
	u, err := s.Users().Get(ctx, "u")
	if err != nil {
		t.Fatal(err)
	}
	u.Status = "disabled"
	if err = s.Users().Update(ctx, u); err != nil {
		t.Fatal(err)
	}
	if _, err = s.AccessRequests().Decide(ctx, "a", r.ID, "inactive-approval", RequestDecision{Action: "approve", ExpectedVersion: 1, Capabilities: []string{"diagnose"}, DurationDays: 7, Note: "approve"}); !errors.Is(err, ErrAccessRequestForbidden) {
		t.Fatalf("inactive applicant approved: %v", err)
	}
	result, err := s.AccessRequests().Decide(ctx, "a", r.ID, "inactive-rejection", RequestDecision{Action: "reject", ExpectedVersion: 1, Note: "申请账号已停用"})
	if err != nil || result.Request.Status != RequestRejected {
		t.Fatalf("cannot close inactive request: %+v %v", result, err)
	}
}

func TestRequestApprovalWithdrawRace(t *testing.T) {
	runRequestApprovalWithdrawRace(t, newTestStore(t))
}
func TestRequestApprovalWithdrawRaceMySQL(t *testing.T) {
	s := openMySQLIsolated(t)
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	runRequestApprovalWithdrawRace(t, s)
}
func runRequestApprovalWithdrawRace(t *testing.T, s Store) {
	// Independent service instances share the database, not their process locks.
	primary := s.(*dbStore)
	other := &dbStore{db: primary.db, dialect: primary.dialect}
	entry := seedAccessRequests(t, s)
	ctx := context.Background()
	in := requestInput()
	in.EntryID = entry.EntryID
	in.CatalogVersion = entry.Version
	r, err := s.AccessRequests().Submit(ctx, "u", "race-submit-key", in)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, e := s.AccessRequests().ActOwn(ctx, "u", r.ID, AccessRequestAction{Action: "withdraw", ExpectedVersion: 1})
		results <- e
	}()
	go func() {
		defer wg.Done()
		_, e := other.AccessRequests().Decide(ctx, "a", r.ID, "race-decision-key", RequestDecision{Action: "approve", ExpectedVersion: 1, Capabilities: []string{"diagnose"}, DurationDays: 7, Note: "approve"})
		results <- e
	}()
	wg.Wait()
	close(results)
	wins, conflicts := 0, 0
	for e := range results {
		if e == nil {
			wins++
		} else if errors.Is(e, ErrConcurrentUpdate) {
			conflicts++
		} else {
			t.Fatal(e)
		}
	}
	if wins != 1 || conflicts != 1 {
		t.Fatalf("wins=%d conflicts=%d", wins, conflicts)
	}
}
