package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestV21Ledger(t *testing.T) {
	runV21Ledger(t, chatStoreOf(t).(*dbStore))
}

func runV21Ledger(t *testing.T, db *dbStore) {
	t.Helper()
	cleanLedgerTables(t, db)
	t.Run("task events", func(t *testing.T) { testV21TaskEvents(t, db) })
	t.Run("outbox", func(t *testing.T) { testV21Outbox(t, db) })
	t.Run("idempotency", func(t *testing.T) { testV21Idempotency(t, db) })
	t.Run("collaboration atomicity", func(t *testing.T) { testV21Collaboration(t, db) })
	t.Run("cleanup", func(t *testing.T) { testV21Cleanup(t, db) })
}

func testV21TaskEvents(t *testing.T, db *dbStore) {
	cleanLedgerTables(t, db)
	ctx := context.Background()
	spec := taskSpecV20()
	mustV20(t, db.CreateTask(ctx, spec))
	spec.TaskID = "other"
	mustV20(t, db.CreateTask(ctx, spec))

	const n = 12
	start := make(chan struct{})
	results := make(chan error, 2)
	for worker := range 2 {
		go func() {
			<-start
			for i := range n {
				_, err := db.AppendTaskEvent(ctx, "task", fmt.Sprintf("%d-%d", worker, i), "task.updated", "{}")
				if err != nil {
					results <- err
					return
				}
			}
			results <- nil
		}()
	}
	close(start)
	first, second := <-results, <-results
	mustV20(t, first)
	mustV20(t, second)
	events, err := db.ListTaskEvents(ctx, "task", 0, 2*n+1)
	mustV20(t, err)
	if len(events) != 2*n {
		t.Fatalf("expected %d events, got %d", 2*n, len(events))
	}
	for i, event := range events {
		if event.Seq != int64(i+1) {
			t.Fatalf("event %d has seq %d", i, event.Seq)
		}
	}
	page, err := db.ListTaskEvents(ctx, "task", 3, 2)
	mustV20(t, err)
	if !slices.Equal(page, events[3:5]) {
		t.Fatalf("unexpected event page: %+v", page)
	}
	other, err := db.AppendTaskEvent(ctx, "other", "other-event", "task.updated", "{}")
	mustV20(t, err)
	if other.Seq != 1 {
		t.Fatalf("other task starts at %d", other.Seq)
	}
	original := events[0]
	replay, err := db.AppendTaskEvent(ctx, "task", original.EventID, original.Type, original.Payload)
	mustV20(t, err)
	if *replay != original {
		t.Fatalf("unexpected replay: %+v", replay)
	}
	for _, conflict := range []struct{ task, typ, payload string }{
		{"other", original.Type, original.Payload},
		{"task", "run.updated", original.Payload},
		{"task", original.Type, "[]"},
	} {
		_, err := db.AppendTaskEvent(ctx, conflict.task, original.EventID, conflict.typ, conflict.payload)
		requireV19Error(t, err, ErrTaskEventConflict)
	}
	_, err = db.AppendTaskEvent(ctx, "missing", "new", "task.updated", "{}")
	requireV19Error(t, err, ErrNotFound)
	if _, err := db.AppendTaskEvent(ctx, "task", "invalid", "task.updated", "{"); err == nil {
		t.Fatal("invalid JSON accepted")
	}
}

func v21OutboxEvent(id string) OutboxEvent {
	return OutboxEvent{EventID: id, AggregateID: "task", AggregateType: "task", Revision: 1, Type: "task.updated", Payload: "{}"}
}

func testV21Outbox(t *testing.T, db *dbStore) {
	cleanLedgerTables(t, db)
	ctx := context.Background()
	event := v21OutboxEvent("event")
	mustV20(t, db.EnqueueOutboxEvent(ctx, event))
	requireV19Error(t, db.EnqueueOutboxEvent(ctx, event), ErrExists)
	type result struct {
		event *OutboxEvent
		err   error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for _, worker := range []string{"worker-a", "worker-b"} {
		go func() {
			<-start
			e, err := db.ClaimOutboxEvent(ctx, worker, time.Minute)
			results <- result{e, err}
		}()
	}
	close(start)
	first, second := <-results, <-results
	mustV20(t, first.err)
	mustV20(t, second.err)
	if first.event == nil {
		first, second = second, first
	}
	if first.event == nil || second.event != nil || !first.event.LeaseUntil.Valid || !first.event.ClaimedBy.Valid {
		t.Fatalf("expected exactly one active claim: %+v %+v", first.event, second.event)
	}
	execV19TestSQL(t, db, "UPDATE platform_outbox SET lease_until=? WHERE event_id=?", executionNow().Add(-time.Second), event.EventID)
	reclaimed, err := db.ClaimOutboxEvent(ctx, "worker-c", time.Minute)
	mustV20(t, err)
	if reclaimed == nil || reclaimed.EventID != event.EventID || reclaimed.ClaimedBy.String != "worker-c" {
		t.Fatalf("expired lease not reclaimed: %+v", reclaimed)
	}
	for i, delay := range []time.Duration{
		time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second,
		32 * time.Second, 64 * time.Second, 128 * time.Second, 256 * time.Second, 5 * time.Minute, 5 * time.Minute,
	} {
		before := executionNow()
		mustV20(t, db.RetryOutboxDelivery(ctx, event.EventID))
		after := executionNow()
		got, err := db.GetOutboxEvent(ctx, event.EventID)
		mustV20(t, err)
		if got.Attempts != i+1 || got.ClaimedBy.Valid || got.LeaseUntil.Valid ||
			got.NextAttemptAt.Before(before.Add(delay)) || got.NextAttemptAt.After(after.Add(delay)) {
			t.Fatalf("retry %d, expected delay %v: %+v", i+1, delay, got)
		}
	}
	got, err := db.ClaimOutboxEvent(ctx, "worker-d", time.Minute)
	mustV20(t, err)
	if got != nil {
		t.Fatalf("backoff ignored: %+v", got)
	}
	checkGroup := func(group string, want int) {
		t.Helper()
		items, err := db.ListUnackedOutboxEvents(ctx, group, 5)
		mustV20(t, err)
		if len(items) != want || (want == 1 && items[0].EventID != event.EventID) {
			t.Fatalf("group %s has unexpected events: %+v", group, items)
		}
	}
	checkGroup("gateway-a", 1)
	checkGroup("gateway-b", 1)
	mustV20(t, db.AckOutboxGroup(ctx, event.EventID, "gateway-a"))
	mustV20(t, db.AckOutboxGroup(ctx, event.EventID, "gateway-a"))
	checkGroup("gateway-a", 0)
	checkGroup("gateway-b", 1)
	mustV20(t, db.AckOutboxGroup(ctx, event.EventID, "gateway-b"))
	checkGroup("gateway-b", 0)
	acks, err := db.ListOutboxGroupAcks(ctx, event.EventID)
	mustV20(t, err)
	if !slices.Equal(acks, []string{"gateway-a", "gateway-b"}) {
		t.Fatalf("unexpected ACKs: %v", acks)
	}
	got, err = db.GetOutboxEvent(ctx, event.EventID)
	mustV20(t, err)
	if got.DeliveredAt.Valid {
		t.Fatal("group ACK marked delivered")
	}
	mustV20(t, db.ConfirmOutboxDelivery(ctx, event.EventID))
	delivered, err := db.GetOutboxEvent(ctx, event.EventID)
	mustV20(t, err)
	mustV20(t, db.ConfirmOutboxDelivery(ctx, event.EventID))
	again, err := db.GetOutboxEvent(ctx, event.EventID)
	mustV20(t, err)
	if !delivered.DeliveredAt.Valid || again.DeliveredAt != delivered.DeliveredAt {
		t.Fatalf("unexpected delivery timestamps: %+v %+v", delivered, again)
	}
	requireV19Error(t, db.RetryOutboxDelivery(ctx, event.EventID), ErrOutboxConflict)
	// Make next_attempt_at eligible to isolate the delivered filter.
	execV19TestSQL(t, db, "UPDATE platform_outbox SET next_attempt_at=? WHERE event_id=?", executionNow(), event.EventID)
	got, err = db.ClaimOutboxEvent(ctx, "worker-d", time.Minute)
	mustV20(t, err)
	if got != nil {
		t.Fatalf("delivered event was reclaimed: %+v", got)
	}
	checkGroup("gateway-c", 0)
	requireV19Error(t, db.ConfirmOutboxDelivery(ctx, "missing"), ErrNotFound)
	requireV19Error(t, db.AckOutboxGroup(ctx, "missing", "gateway-a"), ErrNotFound)
}

func testV21Idempotency(t *testing.T, db *dbStore) {
	cleanLedgerTables(t, db)
	ctx := context.Background()
	type result struct {
		record *IdempotencyRecord
		err    error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for range 2 {
		go func() {
			<-start
			r, err := db.BeginIdempotent(ctx, "owner", "POST", "/tasks", "key", "digest")
			results <- result{r, err}
		}()
	}
	close(start)
	first, second := <-results, <-results
	mustV20(t, first.err)
	mustV20(t, second.err)
	if first.record.Inserted == second.record.Inserted {
		t.Fatalf("expected one insert and one replay: %+v %+v", first.record, second.record)
	}
	record := *first.record
	record.Inserted = false
	second.record.Inserted = false
	if !record.CreatedAt.Equal(second.record.CreatedAt) || !record.ExpiresAt.Equal(second.record.ExpiresAt) ||
		record.ExpiresAt.Sub(record.CreatedAt) != 90*24*time.Hour {
		t.Fatalf("unexpected idempotency timestamps: %+v %+v", record, second.record)
	}
	record.CreatedAt, record.ExpiresAt = second.record.CreatedAt, second.record.ExpiresAt
	if record != *second.record {
		t.Fatalf("unexpected duplicate record or expiry: %+v %+v", record, second.record)
	}
	_, err := db.BeginIdempotent(ctx, "owner", "POST", "/tasks", "key", "other")
	requireV19Error(t, err, ErrIdempotencyConflict)
	requireV19Error(t, db.CompleteIdempotent(ctx, "owner", "POST", "/tasks", "key", "other", 201, "{}"), ErrIdempotencyConflict)
	requireV19Error(t, db.CompleteIdempotent(ctx, "owner", "POST", "/tasks", "missing", "digest", 201, "{}"), ErrNotFound)
	if err := db.CompleteIdempotent(ctx, "owner", "POST", "/tasks", "key", "digest", 201, "{"); err == nil {
		t.Fatal("invalid JSON accepted")
	}
	const response = `{"taskId":"task"}`
	mustV20(t, db.CompleteIdempotent(ctx, "owner", "POST", "/tasks", "key", "digest", 201, response))
	got, err := db.BeginIdempotent(ctx, "owner", "POST", "/tasks", "key", "digest")
	mustV20(t, err)
	if got.Inserted || !got.Response.Valid || got.Response.String != response || !got.StatusCode.Valid || got.StatusCode.Int64 != 201 {
		t.Fatalf("completed response not replayed: %+v", got)
	}
}

func testV21Collaboration(t *testing.T, db *dbStore) {
	cleanLedgerTables(t, db)
	ctx := context.Background()
	mustV20(t, db.CreateTask(ctx, taskSpecV20()))
	comment := CommentSpec{CommentID: "comment", TaskID: "task", AuthorID: "owner", Body: "body"}
	review := ReviewSpec{ReviewID: "review", TaskID: "task", ReviewerID: "owner", Conclusion: "verified"}
	user := &User{ID: "v21-share-user", Username: "v21-share-user", Status: "active"}
	mustV20(t, db.Users().Create(ctx, user))
	t.Cleanup(func() { mustV20(t, db.Users().Delete(ctx, user.ID)) })
	share := ShareSpec{TaskID: "task", UserID: user.ID, GrantedBy: "owner", Rights: "read"}
	trigger := "CREATE TRIGGER fail_v21_outbox BEFORE INSERT ON platform_outbox FOR EACH ROW BEGIN SELECT RAISE(ABORT, 'v21 forced failure'); END"
	if db.dialect.name() == "mysql" {
		trigger = "CREATE TRIGGER fail_v21_outbox BEFORE INSERT ON platform_outbox FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'v21 forced failure'"
	}
	execV19TestSQL(t, db, "DROP TRIGGER IF EXISTS fail_v21_outbox")
	execV19TestSQL(t, db, trigger)
	t.Cleanup(func() { execV19TestSQL(t, db, "DROP TRIGGER IF EXISTS fail_v21_outbox") })
	for _, err := range []error{db.CreateComment(ctx, comment), db.CreateReview(ctx, review), db.UpsertShare(ctx, share)} {
		if err == nil || !strings.Contains(err.Error(), "v21 forced failure") {
			t.Fatalf("expected outbox insert failure, got %v", err)
		}
	}
	_, err := db.GetShare(ctx, share.TaskID, share.UserID)
	requireV19Error(t, err, ErrNotFound)
	_, err = db.GetComment(ctx, comment.CommentID)
	requireV19Error(t, err, ErrNotFound)
	_, err = db.GetReview(ctx, review.ReviewID)
	requireV19Error(t, err, ErrNotFound)
	task, err := db.GetTask(ctx, "task")
	mustV20(t, err)
	if task.Revision != 1 || task.LatestReviewID != "" {
		t.Fatalf("task update survived rollback: %+v", task)
	}
	assertV21Counts(t, db, 0, 0)
	execV19TestSQL(t, db, "DROP TRIGGER fail_v21_outbox")
	mustV20(t, db.CreateComment(ctx, comment))
	mustV20(t, db.CreateReview(ctx, review))
	mustV20(t, db.UpsertShare(ctx, share))
	execV19TestSQL(t, db, trigger)
	err = db.DeleteShare(ctx, share.TaskID, share.UserID)
	if err == nil || !strings.Contains(err.Error(), "v21 forced failure") {
		t.Fatalf("expected delete share outbox insert failure, got %v", err)
	}
	_, err = db.GetShare(ctx, share.TaskID, share.UserID)
	mustV20(t, err)
	assertV21Counts(t, db, 3, 3)
	execV19TestSQL(t, db, "DROP TRIGGER fail_v21_outbox")
	mustV20(t, db.DeleteShare(ctx, share.TaskID, share.UserID))
	events, err := db.ListTaskEvents(ctx, "task", 0, 5)
	mustV20(t, err)
	if len(events) != 4 || events[0].Type != "comment.created" || events[1].Type != "task.updated" ||
		events[2].Type != "task.updated" || events[3].Type != "task.updated" ||
		events[2].Payload != `{"revision":3,"taskId":"task"}` || events[3].Payload != `{"revision":4,"taskId":"task"}` ||
		events[0].Payload != `{"commentId":"comment","revision":1}` ||
		events[1].Payload != `{"latestReviewId":"review","revision":2,"taskId":"task"}` {
		t.Fatalf("unexpected collaboration events: %+v", events)
	}
	for _, e := range events {
		outbox, err := db.GetOutboxEvent(ctx, e.EventID)
		mustV20(t, err)
		if outbox.AggregateType != "task" || outbox.AggregateID != "task" || outbox.Revision != e.Seq ||
			outbox.Type != e.Type || outbox.Payload != e.Payload || outbox.Attempts != 0 ||
			!outbox.CreatedAt.Equal(e.CreatedAt) || !outbox.NextAttemptAt.Equal(e.CreatedAt) {
			t.Fatalf("unexpected collaboration outbox event: %+v", outbox)
		}
	}
}

func v21Counts(t *testing.T, db *dbStore) (events, outbox int) {
	t.Helper()
	mustV20(t, db.db.QueryRow("SELECT COUNT(*) FROM task_events").Scan(&events))
	mustV20(t, db.db.QueryRow("SELECT COUNT(*) FROM platform_outbox").Scan(&outbox))
	return events, outbox
}

func assertV21Counts(t *testing.T, db *dbStore, events, outbox int) {
	t.Helper()
	gotEvents, gotOutbox := v21Counts(t, db)
	if gotEvents != events || gotOutbox != outbox {
		t.Fatalf("events/outbox = %d/%d, want %d/%d", gotEvents, gotOutbox, events, outbox)
	}
}

func testV21Cleanup(t *testing.T, db *dbStore) {
	cleanLedgerTables(t, db)
	ctx := context.Background()
	mustV20(t, db.CreateTask(ctx, taskSpecV20()))
	cutoff := executionNow()
	old := cutoff.Add(-time.Hour)
	for i := 1; i <= 502; i++ {
		id := fmt.Sprintf("cleanup-%03d", i)
		eventTime, expiry := old, cutoff
		var delivered any = old
		if i == 502 {
			eventTime, expiry, delivered = cutoff, cutoff.Add(time.Hour), nil
		}
		execV19TestSQL(t, db, "INSERT INTO task_events (task_id,seq,event_id,`type`,payload,created_at) VALUES (?,?,?,?,?,?)", "task", i, id, "task.updated", "{}", eventTime)
		execV19TestSQL(t, db, "INSERT INTO platform_outbox (event_id,aggregate_type,aggregate_id,revision,`type`,payload,created_at,next_attempt_at,delivered_at) VALUES (?,?,?,?,?,?,?,?,?)",
			id, "task", "task", 1, "task.updated", "{}", eventTime, eventTime, delivered)
		execV19TestSQL(t, db, "INSERT INTO api_idempotency (principal,`method`,`path`,idem_key,fingerprint,created_at,expires_at) VALUES (?,?,?,?,?,?,?)",
			"owner", "POST", "/tasks", id, "digest", old, expiry)
	}
	mustV20(t, db.AckOutboxGroup(ctx, "cleanup-001", "gateway-a"))
	mustV20(t, db.AckOutboxGroup(ctx, "cleanup-502", "gateway-a"))
	for name, purge := range map[string]func(context.Context, time.Time, int) (int64, error){
		"events": db.PurgeTaskEvents, "outbox": db.PurgeOutboxDelivered, "idempotency": db.PurgeIdempotencyExpired,
	} {
		t.Run(name, func(t *testing.T) {
			for _, want := range []int64{500, 1, 0} {
				got, err := purge(ctx, cutoff, 1000)
				mustV20(t, err)
				if got != want {
					t.Fatalf("purged %d, want %d", got, want)
				}
			}
		})
	}
	assertV21Counts(t, db, 1, 1)
	acks, err := db.ListOutboxGroupAcks(ctx, "cleanup-001")
	mustV20(t, err)
	if len(acks) != 0 {
		t.Fatalf("orphan ACKs: %v", acks)
	}
	acks, err = db.ListOutboxGroupAcks(ctx, "cleanup-502")
	mustV20(t, err)
	if len(acks) != 1 {
		t.Fatalf("live event lost ACKs: %v", acks)
	}
	_, err = db.GetIdempotent(ctx, "owner", "POST", "/tasks", "cleanup-502")
	mustV20(t, err)
}
