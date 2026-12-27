package store

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/sse"
)

func TestChatIdempotencyLifecycle(t *testing.T) {
	testChatIdempotencyLifecycle(t, newTestStore(t))
}

func TestChatIdempotencyLifecycleMySQL(t *testing.T) {
	st := openMySQLIsolated(t)
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	testChatIdempotencyLifecycle(t, st)
}

func testChatIdempotencyLifecycle(t *testing.T, st Store) {
	t.Helper()
	ctx := context.Background()
	cs := st.(ChatStore)
	db := st.(*dbStore)
	now := time.Now().UTC()
	createIdem := func(user, key, material string) *ChatIdempotency {
		return &ChatIdempotency{UserID: user, Operation: IdempotencyOperationCreateSession, Key: key, Material: material}
	}
	sendIdem := func(user, key, material string) *ChatIdempotency {
		return &ChatIdempotency{UserID: user, Operation: IdempotencyOperationSendMessage, Key: key, Material: material}
	}

	draft := &session.Session{
		ID: "draft-s", UserID: "u", Mode: session.ModeGeneral,
		PendingFirstTurn: true, CreatedAt: now, LastModified: now,
	}
	first, err := cs.CommitChat(ctx, ChatCommit{
		CreateSession: true, CommandID: "create-session:draft-s", SessionID: draft.ID,
		Session: draft, Idempotency: createIdem("u", "draft-1", "target=general"),
	})
	if err != nil || first.Idempotency.Duplicate {
		t.Fatalf("create first = %+v, %v", first, err)
	}
	list, err := st.Sessions().List(ctx)
	if err != nil || len(list) != 1 || !list[0].PendingFirstTurn {
		t.Fatalf("pending draft index = %+v, %v", list, err)
	}

	other := &session.Session{ID: "draft-other", UserID: "u", Mode: session.ModeGeneral, CreatedAt: now, LastModified: now}
	dup, err := cs.CommitChat(ctx, ChatCommit{
		CreateSession: true, CommandID: "create-session:draft-other", SessionID: other.ID,
		Session: other, Idempotency: createIdem("u", "draft-1", "target=general"),
	})
	if err != nil || !dup.Idempotency.Duplicate || dup.Idempotency.SessionID != "draft-s" {
		t.Fatalf("duplicate create = %+v, %v", dup, err)
	}
	if _, err := st.Sessions().Get(ctx, other.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("duplicate create inserted a session: %v", err)
	}
	if _, err := cs.CommitChat(ctx, ChatCommit{
		CreateSession: true, CommandID: "create-conflict", SessionID: "draft-x",
		Session:     &session.Session{ID: "draft-x", UserID: "u", Mode: session.ModeGeneral},
		Idempotency: createIdem("u", "draft-1", "target=general&cluster=prod"),
	}); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("changed target error = %v", err)
	}
	if _, err := cs.CommitChat(ctx, ChatCommit{
		CreateSession: true, CommandID: "create-user2", SessionID: "user2-s",
		Session:     &session.Session{ID: "user2-s", UserID: "u2", Mode: session.ModeGeneral},
		Idempotency: createIdem("u2", "draft-1", "target=general"),
	}); err != nil {
		t.Fatalf("same key for another user must be independent: %v", err)
	}

	updated := *draft
	updated.PendingFirstTurn = false
	updated.AddMessage(session.Message{Role: "user", Type: "text", Content: "hello", Timestamp: now})
	turn := &session.Turn{
		ID: "turn-1", SessionID: draft.ID, UserID: "u",
		Status: session.TurnPending, Input: "hello", CreatedAt: now, UpdatedAt: now,
	}
	res, err := cs.CommitChat(ctx, ChatCommit{
		SessionID: draft.ID, CommandID: "reserve:turn-1", ExpectedHead: 0,
		Turn: turn, Session: &updated,
		Events: []sse.Event{sse.NewEvent(draft.ID, turn.ID, sse.EventTurnStatus, sse.TurnStatusData{
			TurnID: turn.ID, SessionID: draft.ID, Status: sse.TurnPending, Input: "hello",
		})},
		Idempotency: sendIdem("u", "draft-1", "session=draft-s;query=hello;model=m;skills=[]"),
	})
	if err != nil || res.Idempotency.Duplicate {
		t.Fatalf("reserve turn = %+v, %v", res, err)
	}
	head, _, err := cs.ChatHead(ctx, draft.ID)
	if err != nil || head != 1 {
		t.Fatalf("head after reserve = %d, %v", head, err)
	}
	stored, err := st.Sessions().Get(ctx, draft.ID)
	if err != nil || stored.PendingFirstTurn || len(stored.Messages) != 1 || stored.Messages[0].Content != "hello" {
		t.Fatalf("visible session = %+v, %v", stored, err)
	}

	dupTurn, err := cs.CommitChat(ctx, ChatCommit{
		SessionID: draft.ID, CommandID: "reserve:turn-dup", ExpectedHead: 999,
		Turn:        &session.Turn{ID: "turn-dup", SessionID: draft.ID, UserID: "u", Status: session.TurnPending, Input: "hello"},
		Idempotency: sendIdem("u", "draft-1", "session=draft-s;query=hello;model=m;skills=[]"),
	})
	if err != nil || !dupTurn.Idempotency.Duplicate || dupTurn.Idempotency.TurnID != "turn-1" ||
		dupTurn.Idempotency.TurnStatus != session.TurnPending {
		t.Fatalf("duplicate reserve = %+v, %v", dupTurn, err)
	}
	turns, err := st.Turns().ListBySession(ctx, draft.ID)
	if err != nil || len(turns) != 1 {
		t.Fatalf("duplicate reserve added turns: %+v, %v", turns, err)
	}
	if _, err := cs.CommitChat(ctx, ChatCommit{
		SessionID: draft.ID, CommandID: "reserve-conflict", ExpectedHead: 1,
		Idempotency: sendIdem("u", "draft-1", "session=draft-s;query=CHANGED;model=m;skills=[]"),
	}); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("changed query error = %v", err)
	}

	done := *turn
	done.Status, done.Output = session.TurnDone, "answer"
	if _, err := cs.CommitChat(ctx, ChatCommit{
		SessionID: draft.ID, CommandID: "finish:turn-1", ExpectedHead: head, Turn: &done,
		Events: []sse.Event{sse.NewEvent(draft.ID, done.ID, sse.EventTurnStatus, sse.TurnStatusData{
			TurnID: done.ID, SessionID: draft.ID, Status: sse.TurnDone, Input: done.Input,
		})},
	}); err != nil {
		t.Fatalf("finish turn: %v", err)
	}
	lookup, err := db.LookupChatIdempotency(ctx, "u", IdempotencyOperationSendMessage, "draft-1", "session=draft-s;query=hello;model=m;skills=[]")
	if err != nil || !lookup.Duplicate || lookup.TurnID != "turn-1" || lookup.TurnStatus != session.TurnDone {
		t.Fatalf("lookup send = %+v, %v", lookup, err)
	}

	// The dedup row never stores raw request content.
	var leaked int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM session_idempotency_keys WHERE fingerprint LIKE '%hello%' OR session_id LIKE '%hello%' OR turn_id LIKE '%hello%'`).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("idempotency leak count=%d err=%v", leaked, err)
	}
	var fingerprint string
	if err := db.db.QueryRow(`SELECT fingerprint FROM session_idempotency_keys WHERE user_id='u' AND operation=? AND idem_key='draft-1'`, IdempotencyOperationCreateSession).Scan(&fingerprint); err != nil || len(fingerprint) != 64 {
		t.Fatalf("fingerprint = %q, %v", fingerprint, err)
	}

	if err := st.Sessions().Delete(ctx, draft.ID); err != nil {
		t.Fatalf("delete session: %v", err)
	}
	if _, err := cs.CommitChat(ctx, ChatCommit{
		CreateSession: true, CommandID: "create-after-delete", SessionID: "after-delete",
		Session:     &session.Session{ID: "after-delete", UserID: "u", Mode: session.ModeGeneral},
		Idempotency: createIdem("u", "draft-1", "target=general"),
	}); !errors.Is(err, ErrIdempotencyExpired) {
		t.Fatalf("create after delete = %v", err)
	}
	if _, err := cs.CommitChat(ctx, ChatCommit{
		SessionID: draft.ID, CommandID: "send-after-delete", ExpectedHead: 0,
		Idempotency: sendIdem("u", "draft-1", "session=draft-s;query=hello;model=m;skills=[]"),
	}); !errors.Is(err, ErrIdempotencyExpired) {
		t.Fatalf("send after delete = %v", err)
	}

	// Expired pending drafts are cleaned while the invalidation marker remains.
	expired := &session.Session{ID: "expired-s", UserID: "u3", Mode: session.ModeGeneral, PendingFirstTurn: true}
	if _, err := cs.CommitChat(ctx, ChatCommit{
		CreateSession: true, CommandID: "create-session:expired", SessionID: expired.ID,
		Session: expired, Idempotency: createIdem("u3", "expired-key", "target=general"),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.ExecContext(ctx, `UPDATE session_idempotency_keys SET expires_at = ? WHERE user_id='u3' AND operation=? AND idem_key='expired-key'`, time.Now().UTC().Add(-time.Hour), IdempotencyOperationCreateSession); err != nil {
		t.Fatal(err)
	}
	if _, err := cs.CommitChat(ctx, ChatCommit{
		CreateSession: true, CommandID: "create-expired-retry", SessionID: "expired-retry",
		Session:     &session.Session{ID: "expired-retry", UserID: "u3", Mode: session.ModeGeneral},
		Idempotency: createIdem("u3", "expired-key", "target=general"),
	}); !errors.Is(err, ErrIdempotencyExpired) {
		t.Fatalf("expired create retry = %v", err)
	}
	if _, err := st.Sessions().Get(ctx, expired.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired draft not cleaned up: %v", err)
	}
	if _, err := cs.CommitChat(ctx, ChatCommit{
		CreateSession: true, CommandID: "create-expired-late", SessionID: "expired-late",
		Session:     &session.Session{ID: "expired-late", UserID: "u3", Mode: session.ModeGeneral},
		Idempotency: createIdem("u3", "expired-key", "different-target"),
	}); !errors.Is(err, ErrIdempotencyExpired) {
		t.Fatalf("late expired retry = %v", err)
	}
}

func TestChatIdempotencyPersistsAcrossReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "idempotency.db")
	open := func() *dbStore {
		st, err := OpenSQLite(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Migrate(ctx); err != nil {
			st.Close()
			t.Fatal(err)
		}
		return st.(*dbStore)
	}
	first := open()
	firstIdem := &ChatIdempotency{UserID: "u", Operation: IdempotencyOperationCreateSession, Key: "persisted", Material: "general"}
	if _, err := first.CommitChat(ctx, ChatCommit{
		CreateSession: true, CommandID: "create-session:persisted-s", SessionID: "persisted-s",
		Session:     &session.Session{ID: "persisted-s", UserID: "u", Mode: session.ModeGeneral, PendingFirstTurn: true},
		Idempotency: firstIdem,
	}); err != nil {
		t.Fatal(err)
	}
	var secret string
	if err := first.db.QueryRow(`SELECT secret FROM session_idempotency_secret WHERE id='default'`).Scan(&secret); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	second := open()
	defer second.Close()
	res, err := second.CommitChat(ctx, ChatCommit{
		CreateSession: true, CommandID: "create-session:new", SessionID: "new",
		Session:     &session.Session{ID: "new", UserID: "u", Mode: session.ModeGeneral},
		Idempotency: firstIdem,
	})
	if err != nil || !res.Idempotency.Duplicate || res.Idempotency.SessionID != "persisted-s" {
		t.Fatalf("reopen duplicate = %+v, %v", res, err)
	}
	var after string
	if err := second.db.QueryRow(`SELECT secret FROM session_idempotency_secret WHERE id='default'`).Scan(&after); err != nil || after != secret {
		t.Fatalf("idempotency secret not stable across reopen: %q vs %q, %v", secret, after, err)
	}
	if _, err := second.Sessions().Get(ctx, "new"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("reopen duplicate created session: %v", err)
	}
}

func TestChatIdempotencyLookupMissingAndBadOperation(t *testing.T) {
	ctx := context.Background()
	db := newTestStore(t).(*dbStore)
	res, err := db.LookupChatIdempotency(ctx, "u", IdempotencyOperationSendMessage, "absent", "material")
	if err != nil || res.Duplicate || res.Conflict || res.Invalidated {
		t.Fatalf("missing lookup = %+v, %v", res, err)
	}
	if _, err := db.CommitChat(ctx, ChatCommit{
		CreateSession: true, CommandID: "bad-op", SessionID: "bad-op",
		Session:     &session.Session{ID: "bad-op", UserID: "u", Mode: session.ModeGeneral},
		Idempotency: &ChatIdempotency{UserID: "u", Operation: "unknown", Key: "k", Material: "m"},
	}); err != nil {
		t.Fatalf("unknown op create: %v", err)
	}
	_, err = db.CommitChat(ctx, ChatCommit{
		CreateSession: true, CommandID: "bad-op-2", SessionID: "bad-op-2",
		Session:     &session.Session{ID: "bad-op-2", UserID: "u", Mode: session.ModeGeneral},
		Idempotency: &ChatIdempotency{UserID: "u", Operation: "unknown", Key: "k", Material: "m"},
	})
	if !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("unknown op retry = %v", err)
	}
	if !strings.Contains(err.Error(), "idempotency") {
		t.Fatalf("error text = %q", err.Error())
	}
}

func TestReserveRuntimeRunMySQL(t *testing.T) {
	st := openMySQLIsolated(t)
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	chat := st.(ChatStore)
	runs := st.(RuntimeAPIStore)
	sess := &session.Session{ID: "runtime-chat", UserID: "user", Mode: session.ModeGeneral}
	if err := st.Sessions().Create(ctx, sess); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	turn := &session.Turn{ID: "turn", SessionID: sess.ID, UserID: sess.UserID,
		Status: session.TurnPending, Input: "question", CreatedAt: now, UpdatedAt: now}
	spec := &RunSpec{RunID: "run", SessionID: sess.ID, TurnID: turn.ID, Status: "pending",
		Input: `{"mode":"general","query":"question"}`, ModelID: "profile", Skills: "[]"}
	commit := ChatCommit{
		SessionID: sess.ID, CommandID: "reserve:turn", Turn: turn, RuntimeRun: spec,
		Events: []sse.Event{sse.NewEvent(sess.ID, turn.ID, sse.EventTurnStatus, sse.TurnStatusData{
			TurnID: turn.ID, SessionID: sess.ID, Status: sse.TurnPending,
		})},
		Idempotency: &ChatIdempotency{UserID: sess.UserID, Operation: IdempotencyOperationSendMessage,
			Key: "request", Material: "question"},
	}

	spec.TurnID = "wrong-turn"
	if _, err := chat.CommitChat(ctx, commit); !errors.Is(err, ErrRunClaimConflict) {
		t.Fatalf("invalid binding: %v", err)
	}
	turns, err := st.Turns().ListBySession(ctx, sess.ID)
	if err != nil || len(turns) != 0 {
		t.Fatalf("failed reservation left turns: %+v, %v", turns, err)
	}
	head, _, err := chat.ChatHead(ctx, sess.ID)
	if err != nil || head != 0 {
		t.Fatalf("failed reservation advanced head: %d, %v", head, err)
	}

	spec.TurnID = turn.ID
	if _, err := chat.CommitChat(ctx, commit); err != nil {
		t.Fatal(err)
	}
	snapshot, err := runs.GetRunSnapshot(ctx, spec.RunID)
	if err != nil || snapshot.RunSpec != *spec {
		t.Fatalf("queued run: %+v, %v", snapshot, err)
	}

	retryTurn := *turn
	retryTurn.ID = "retry-turn"
	retryRun := *spec
	retryRun.RunID, retryRun.TurnID = "retry-run", retryTurn.ID
	retry := commit
	retry.CommandID, retry.Turn, retry.RuntimeRun = "reserve:retry-turn", &retryTurn, &retryRun
	result, err := chat.CommitChat(ctx, retry)
	if err != nil || !result.Idempotency.Duplicate || result.Idempotency.TurnID != turn.ID {
		t.Fatalf("replayed reservation: %+v, %v", result, err)
	}
	if _, err := runs.GetRunSnapshot(ctx, retryRun.RunID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("replayed reservation enqueued a second run: %v", err)
	}
	if err := st.(*dbStore).RecoverChatRuns(ctx); err != nil {
		t.Fatal(err)
	}
	turns, err = st.Turns().ListBySession(ctx, sess.ID)
	if err != nil || len(turns) != 1 || turns[0].Status != session.TurnPending {
		t.Fatalf("API recovery changed queued turn: %+v, %v", turns, err)
	}
	other := *spec
	other.RunID, other.TurnID, other.Skills = "a-skill-run", "other-turn", `["diagnostic"]`
	other.SessionID = "skill-chat"
	if err := st.Sessions().Create(ctx, &session.Session{ID: other.SessionID, UserID: sess.UserID, Mode: session.ModeGeneral}); err != nil {
		t.Fatal(err)
	}
	if err := st.(TaskRunStore).CreateRun(ctx, other); err != nil {
		t.Fatal(err)
	}
	key := ExecutionRequestKey{Principal: "runtime", Path: "/runs/claims", Key: "claim-general", Fingerprint: "general"}
	receipt, err := runs.ClaimRunRequest(ctx, key, "runtime", time.Minute, true, "agent.general.v1")
	if err != nil || receipt == nil || receipt.Run == nil || receipt.Run.RunID != spec.RunID || receipt.Run.Fence.Generation != 1 {
		t.Fatalf("runtime claim: %+v, %v", receipt, err)
	}
	key.Key = "empty-general"
	receipt, err = runs.ClaimRunRequest(ctx, key, "runtime", time.Minute, true, "agent.general.v1")
	if err != nil || receipt == nil || receipt.StatusCode != 204 {
		t.Fatalf("general runtime should leave skill runs queued: %+v, %v", receipt, err)
	}
}
