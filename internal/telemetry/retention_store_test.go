package telemetry

import (
	"context"
	"strings"
	"testing"
	"time"
)

// Static guards on the ledger SQL: the unit suite has no database, so the
// properties that matter (scoping, floor, idempotency) are pinned on the text.

func TestRestampQueryIsScopedToOwnerLiveRowsWithFloor(t *testing.T) {
	for _, want := range []string{"owner_user_id = $1", "deleted_at IS NULL", "GREATEST(", "created_at + make_interval(hours => $2)"} {
		if !strings.Contains(restampOwnerQuery, want) {
			t.Errorf("restamp query missing %q", want)
		}
	}
}

func TestPreviewQueryIsReadOnlyAndScoped(t *testing.T) {
	q := strings.ToUpper(previewShrinkQuery)
	if strings.Contains(q, "UPDATE ") || strings.Contains(q, "DELETE FROM") || strings.Contains(q, "INSERT ") {
		t.Error("preview must not write")
	}
	if !strings.Contains(previewShrinkQuery, "owner_user_id = $1") || !strings.Contains(previewShrinkQuery, "deleted_at IS NULL") {
		t.Error("preview must be scoped to the caller's live rows")
	}
}

func TestUpsertRetainedIsIdempotentAndNeverExtends(t *testing.T) {
	if !strings.Contains(upsertRetainedQuery, "ON CONFLICT (kind, locator) DO UPDATE") {
		t.Error("ledger upsert must conflict on (kind, locator)")
	}
	tail := upsertRetainedQuery[strings.Index(upsertRetainedQuery, "DO UPDATE"):]
	if strings.Contains(tail, "expires_at") || strings.Contains(tail, "created_at") {
		t.Error("re-registration must not move created_at/expires_at")
	}
}

func TestRetentionStoreNoOpWithoutPool(t *testing.T) {
	s := &Store{}
	ctx := context.Background()
	if err := s.UpsertRetainedObject(ctx, RetainedObject{}); err != ErrNoStore {
		t.Errorf("upsert: %v", err)
	}
	if _, _, err := s.UserRetentionHours(ctx, "u"); err != ErrNoStore {
		t.Errorf("hours: %v", err)
	}
	if _, err := s.GetOrCreateUserSettings(ctx, "u", 4320); err != ErrNoStore {
		t.Errorf("get: %v", err)
	}
	if _, _, err := s.ApplyUserSettings(ctx, "u", 4320, SettingsPatch{}, time.Now()); err != ErrNoStore {
		t.Errorf("apply: %v", err)
	}
	if _, err := s.PreviewRetentionShrink(ctx, "u", 24, time.Now()); err != ErrNoStore {
		t.Errorf("preview: %v", err)
	}
}

func TestClaimStatementsOnlyTakeUnclaimedRows(t *testing.T) {
	for name, q := range map[string]string{
		"projects": claimStudioProjectsQuery, "jobs": claimJobsQuery,
	} {
		if !strings.Contains(q, "user_id IS NULL") || !strings.Contains(q, "session_id") {
			t.Errorf("%s claim must be scoped to the session and unclaimed rows: %s", name, q)
		}
	}
	for _, want := range []string{"owner_user_id IS NULL", "owner_session_id = $2", "deleted_at IS NULL", "GREATEST(", "make_interval(hours => $3)"} {
		if !strings.Contains(claimObjectsQuery, want) {
			t.Errorf("ledger claim missing %q", want)
		}
	}
	if _, err := (&Store{}).ClaimSessionForUser(context.Background(), "u", "s", 4320, time.Now()); err != ErrNoStore {
		t.Errorf("no pool: %v", err)
	}
}

// MM23: the sweeper's SQL. No database in the unit suite, so the properties that
// keep it safe are pinned on the text.

func TestClaimDueLeasesWithSkipLockedAndRespectsAttempts(t *testing.T) {
	for _, want := range []string{
		"FOR UPDATE SKIP LOCKED", "deleted_at IS NULL", "expires_at < $1", "attempts < $4",
		"next_attempt_at IS NULL OR next_attempt_at < $1", "ORDER BY expires_at", "LIMIT $2",
		"SET next_attempt_at = $3",
	} {
		if !strings.Contains(claimDueQuery, want) {
			t.Errorf("claim query missing %q", want)
		}
	}
}

func TestPeekDueIsReadOnly(t *testing.T) {
	q := strings.ToUpper(peekDueQuery)
	for _, bad := range []string{"UPDATE ", "DELETE ", "INSERT ", "FOR UPDATE"} {
		if strings.Contains(q, bad) {
			t.Errorf("dry-run peek must not contain %q", bad)
		}
	}
	if !strings.Contains(peekDueQuery, "(o.expires_at, o.id) >") {
		t.Error("peek must keyset-page so a dry run can walk the whole backlog")
	}
}

func TestRestampAndClaimSkipParkedMetadata(t *testing.T) {
	for name, q := range map[string]string{"restamp": restampOwnerQuery, "claim": claimObjectsQuery} {
		if !strings.Contains(q, "NOT keep_with_account") {
			t.Errorf("%s must leave parked metadata reports alone", name)
		}
	}
}

func TestParkedExpiryIsFarFuture(t *testing.T) {
	if ParkedExpiry.Year() != 9999 {
		t.Errorf("parked sentinel = %v", ParkedExpiry)
	}
}

func TestSweeperStoreNoOpWithoutPool(t *testing.T) {
	s := &Store{}
	ctx := context.Background()
	now := time.Now()
	if _, err := s.ClaimDue(ctx, now, 10, time.Minute, 10); err != ErrNoStore {
		t.Errorf("claim: %v", err)
	}
	if _, err := s.PeekDue(ctx, now, 10, 10, time.Time{}, ""); err != ErrNoStore {
		t.Errorf("peek: %v", err)
	}
	if err := s.MarkLedgerFailed(ctx, "x", "e", now); err != ErrNoStore {
		t.Errorf("fail: %v", err)
	}
	if err := s.AnonymizeJob(ctx, "x"); err != ErrNoStore {
		t.Errorf("anonymize: %v", err)
	}
	if _, err := s.DeleteStudioProjectRows(ctx, "x"); err != ErrNoStore {
		t.Errorf("project: %v", err)
	}
}

func TestNonEmptyDropsBlanks(t *testing.T) {
	got := nonEmpty("a", "", " ", "b")
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Errorf("got %v", got)
	}
}

func TestPurgeRulesKeepTheirSafetyClauses(t *testing.T) {
	// legal_hold rows survive the incident purge.
	if w := purgeRules[PurgeSafetyIncident].where; !strings.Contains(w, "legal_hold = false") || !strings.Contains(w, "retention_until < $1") {
		t.Errorf("incident purge must exclude legal holds and respect retention_until: %s", w)
	}
	// IP scrubs UPDATE (never delete the request row) and only touch rows that hold an address.
	for _, name := range []string{PurgeAPIRequestIPs, PurgeRateLimitIPs} {
		sql := purgeSQL(purgeRules[name])
		if !strings.HasPrefix(sql, "UPDATE ") || strings.Contains(sql, "DELETE") || !strings.Contains(sql, "IS NOT NULL") {
			t.Errorf("%s must be an UPDATE ... SET ip = NULL over rows holding an ip: %s", name, sql)
		}
	}
	if !strings.Contains(purgeRules[PurgeAPIRequestIPs].set, "cf_connecting_ip = NULL") {
		t.Error("cf_connecting_ip must be scrubbed too")
	}
	// Deletes are bounded.
	for _, name := range []string{PurgeUsageCounters, PurgeSafetyIncident, PurgeCleanupRuns, PurgeLedgerDeleted} {
		sql := purgeSQL(purgeRules[name])
		if !strings.HasPrefix(sql, "DELETE FROM ") || !strings.Contains(sql, "LIMIT $2") {
			t.Errorf("%s must be a bounded DELETE: %s", name, sql)
		}
	}
	// The audit purge only ever removes rows that were already stamped deleted.
	if !strings.Contains(purgeRules[PurgeLedgerDeleted].where, "deleted_at IS NOT NULL") {
		t.Error("ledger audit purge must never touch live rows")
	}
	// Dry run is a pure count over the same WHERE.
	for name, r := range purgeRules {
		q := strings.ToUpper(purgeCountSQL(r))
		if !strings.HasPrefix(q, "SELECT COUNT(*)") || strings.Contains(q, "DELETE FROM") || strings.Contains(q, "UPDATE ") {
			t.Errorf("%s dry-run must be a read-only count: %s", name, q)
		}
		if !strings.Contains(purgeCountSQL(r), r.where) {
			t.Errorf("%s dry-run must use the same WHERE as the real rule", name)
		}
	}
	if len(PurgeRuleNames()) != len(purgeRules) {
		t.Error("PurgeRuleNames must list every rule")
	}
}

func TestPurgeBatchRejectsUnknownRuleAndNoPool(t *testing.T) {
	s := &Store{}
	if _, err := s.PurgeBatch(context.Background(), "mm_users", time.Now(), 10, false); err == nil || err == ErrNoStore {
		t.Errorf("unknown rule must be refused before anything else, got %v", err)
	}
	if _, err := s.PurgeBatch(context.Background(), PurgeUsageCounters, time.Now(), 10, false); err != ErrNoStore {
		t.Errorf("no pool: %v", err)
	}
}

// MM24: a "keep longer" pin survives a window change: the re-stamp takes
// max(window rule, floor, pin) for kept_longer rows.
func TestRestampKeepsPinnedRows(t *testing.T) {
	for _, want := range []string{"kept_longer", "THEN expires_at"} {
		if !strings.Contains(restampOwnerQuery, want) {
			t.Errorf("restamp query must honour pins: missing %q", want)
		}
	}
}

func TestJobRecordNoStoreAndBadID(t *testing.T) {
	s := &Store{}
	if _, err := s.JobRecord(context.Background(), "x"); err != ErrNoStore {
		t.Errorf("no store: %v", err)
	}
}

// MM124: the burst_runs sweep never touches a live (unterminated) run.
func TestBurstRunsPurgeNeverTouchesLiveRows(t *testing.T) {
	r, ok := purgeRules[PurgeBurstRuns]
	if !ok || r.table != "burst_runs" {
		t.Fatal("burst_runs rule missing")
	}
	if !strings.Contains(r.where, "terminated_at IS NOT NULL") || !strings.Contains(r.where, "offered_at < $1") {
		t.Errorf("where = %s", r.where)
	}
	if !strings.HasPrefix(purgeSQL(r), "DELETE FROM burst_runs") {
		t.Error("must be a bounded DELETE")
	}
}

// AA16: the notify outbox sweep only ever deletes DELIVERED rows; a pending
// row is never dropped.
func TestPurgeNotifyOutboxOnlyDelivered(t *testing.T) {
	r, ok := purgeRules[PurgeNotifyOutbox]
	if !ok || r.table != "mm_notify_outbox" || r.set != "" {
		t.Fatal("notify_outbox rule missing or not a DELETE")
	}
	if r.where != "delivered_at IS NOT NULL AND delivered_at < $1" {
		t.Errorf("where = %s", r.where)
	}
	if !strings.HasPrefix(purgeSQL(r), "DELETE FROM mm_notify_outbox") {
		t.Error("must be a bounded DELETE")
	}
}

// MM164: tool feedback older than 2 years loses its text, reply email and
// guest session id (an UPDATE, never a DELETE: the counts stay), batch-limited,
// and only rows that still hold one, so a repeat is a no-op.
func TestPurgeToolFeedbackTextNullsOnly(t *testing.T) {
	r, ok := purgeRules[PurgeToolFeedbackText]
	if !ok || r.table != "mm_tool_feedback" {
		t.Fatal("tool_feedback_text rule missing")
	}
	if r.set != "body = NULL, reply_email = NULL, session_id = NULL, has_link = false" {
		t.Errorf("set = %s", r.set)
	}
	if r.where != "created_at < $1 AND (body IS NOT NULL OR reply_email IS NOT NULL OR session_id IS NOT NULL)" {
		t.Errorf("where = %s", r.where)
	}
	sql := purgeSQL(r)
	if !strings.HasPrefix(sql, "UPDATE mm_tool_feedback SET") || !strings.Contains(sql, "LIMIT $2") || strings.Contains(sql, "DELETE") {
		t.Errorf("must be a bounded UPDATE: %s", sql)
	}
}

// MM208: the connector rules sweep by one cutoff each and never touch a live
// grant (not revoked, refresh token not run out, connected).
func TestConnectorPurgeRulesSQL(t *testing.T) {
	for rule, want := range map[string]string{
		PurgeConnectorCalls:    "created_at < $1",
		PurgeConnectorTokens:   "expires_at < $1",
		PurgeConnectorSessions: "expires_at < $1",
	} {
		if r, ok := purgeRules[rule]; !ok || r.where != want || r.set != "" {
			t.Errorf("%s = %+v", rule, r)
		}
	}
	g := purgeRules[PurgeConnectorGrants]
	for _, want := range []string{"revoked_at IS NOT NULL AND revoked_at < $1", "refresh_expires_at IS NOT NULL AND refresh_expires_at < $1", "connected_at IS NULL AND created_at < $1"} {
		if !strings.Contains(g.where, want) {
			t.Errorf("connector_grants where is missing %q", want)
		}
	}
}

// MM208: account deletion removes the connector rows, probing the tables first.
func TestConnectorDeleteSQL(t *testing.T) {
	if !strings.Contains(connectorDeleteUserGrantsSQL, "DELETE FROM mm_connector_grants WHERE user_id = $1::uuid") ||
		!strings.Contains(connectorDeleteUserCallsSQL, "DELETE FROM mm_connector_calls WHERE user_id = $1::uuid") {
		t.Error("account deletion must delete the user's grants and calls")
	}
	if strings.Contains(connectorExportSQL, "hash") {
		t.Error("the export must not read a hash column")
	}
}
