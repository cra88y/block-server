package items

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"block-server/errors"

	"github.com/heroiclabs/nakama-common/runtime"
)

const (
	metaKeyAnalyticsUID        = "analytics_uid"
	storageCollectionSystem    = "system"
	storageKeyAnalyticsUID     = "analytics_uid"
	deletedAnalyticsPrefix     = "del_"
	analyticsSystemActor       = "system"
	analyticsUnknownActor      = "Unknown"
	analyticsUIDCacheCapPerGen = 50_000
)

type boundedUIDCache struct {
	mu   sync.RWMutex
	cap  int
	curr map[string]string
	prev map[string]string
}

func newBoundedUIDCache(capPerGen int) *boundedUIDCache {
	return &boundedUIDCache{
		cap:  capPerGen,
		curr: make(map[string]string),
		prev: make(map[string]string),
	}
}

func (c *boundedUIDCache) Load(userID string) (string, bool) {
	c.mu.RLock()
	if v, ok := c.curr[userID]; ok {
		c.mu.RUnlock()
		return v, true
	}
	_, inPrev := c.prev[userID]
	c.mu.RUnlock()
	if !inPrev {
		return "", false
	}

	// Re-verify inside Lock so a concurrent Delete (account erasure) cannot be resurrected.
	c.mu.Lock()
	defer c.mu.Unlock()
	if v, ok := c.curr[userID]; ok {
		return v, true
	}
	v, ok := c.prev[userID]
	if !ok {
		return "", false
	}
	if len(c.curr) >= c.cap {
		c.prev = c.curr
		c.curr = make(map[string]string, c.cap/4)
	}
	c.curr[userID] = v
	return v, true
}

func (c *boundedUIDCache) Store(userID, uid string) {
	if userID == "" || uid == "" {
		return
	}
	c.mu.Lock()
	if len(c.curr) >= c.cap {
		c.prev = c.curr
		c.curr = make(map[string]string, c.cap/4)
	}
	c.curr[userID] = uid
	c.mu.Unlock()
}

func (c *boundedUIDCache) Delete(userID string) {
	if userID == "" {
		return
	}
	c.mu.Lock()
	delete(c.curr, userID)
	delete(c.prev, userID)
	c.mu.Unlock()
}

var (
	telemetryNK       runtime.NakamaModule
	analyticsUIDCache = newBoundedUIDCache(analyticsUIDCacheCapPerGen) // 2-gen bounded severed analytics UUIDv4 map
	payloadUserIDKeys = []string{"from_user_id", "to_user_id", "FromUserId", "ToUserId", "reporter_id", "opponent_id", "winner_id", "loser_id", "userID", "user_id"}
)

// InitTelemetryRuntime binds the Nakama runtime handle once so server-authoritative telemetry can resolve
// severed analytics IDs cleanly without hot-path Postgres SQL.
func InitTelemetryRuntime(_ *sql.DB, nk runtime.NakamaModule) {
	telemetryNK = nk
}

func newUUIDv4() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("anon-%d", time.Now().UnixNano())
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func anonymizedDeletedID(userID string) string {
	sum := sha256.Sum256([]byte("deleted:" + userID))
	return deletedAnalyticsPrefix + hex.EncodeToString(sum[:8])
}

func isUnmappedAnalyticsActor(userID string) bool {
	return userID == "" || userID == analyticsSystemActor || strings.EqualFold(userID, analyticsUnknownActor)
}

func CacheAnalyticsUID(userID, analyticsUID string) {
	if userID != "" && analyticsUID != "" {
		analyticsUIDCache.Store(userID, analyticsUID)
	}
}

func EvictAnalyticsUID(userID string) {
	if userID != "" {
		analyticsUIDCache.Delete(userID)
	}
}

type analyticsUIDRecord struct {
	AnalyticsUID string `json:"analytics_uid"`
}

func buildAnalyticsUIDWrite(userID, analyticsUID string) *runtime.StorageWrite {
	val, _ := json.Marshal(analyticsUIDRecord{AnalyticsUID: analyticsUID})
	return &runtime.StorageWrite{
		Collection:      storageCollectionSystem,
		Key:             storageKeyAnalyticsUID,
		UserID:          userID,
		Value:           string(val),
		PermissionRead:  0,
		PermissionWrite: 0,
		Version:         "*",
	}
}

func readAnalyticsUIDFromStorage(ctx context.Context, nk runtime.NakamaModule, userID string) string {
	objs, err := nk.StorageRead(ctx, []*runtime.StorageRead{{
		Collection: storageCollectionSystem,
		Key:        storageKeyAnalyticsUID,
		UserID:     userID,
	}})
	if err != nil || len(objs) == 0 {
		return ""
	}
	var rec analyticsUIDRecord
	if json.Unmarshal([]byte(objs[0].Value), &rec) == nil {
		return rec.AnalyticsUID
	}
	return ""
}

// EnsureAnalyticsUID returns the user's severed analytics_uid from server-only OCC storage
// (backfilling legacy users.metadata values on first read) and caches it in memory.
func EnsureAnalyticsUID(ctx context.Context, _ *sql.DB, nk runtime.NakamaModule, logger runtime.Logger, userID string) string {
	if isUnmappedAnalyticsActor(userID) {
		return userID
	}
	if cached, ok := analyticsUIDCache.Load(userID); ok {
		return cached
	}
	if nk == nil {
		return anonymizedDeletedID(userID)
	}

	if uid := readAnalyticsUIDFromStorage(ctx, nk, userID); uid != "" {
		analyticsUIDCache.Store(userID, uid)
		return uid
	}

	account, err := nk.AccountGetId(ctx, userID)
	if err != nil || account == nil || account.User == nil {
		return anonymizedDeletedID(userID)
	}

	// Preserve existing cohorts by adopting legacy users.metadata["analytics_uid"] before minting fresh.
	uid := ""
	var meta map[string]interface{}
	if json.Unmarshal([]byte(account.User.Metadata), &meta) == nil {
		if legacyUID, ok := meta[metaKeyAnalyticsUID].(string); ok {
			uid = legacyUID
		}
	}
	if uid == "" {
		uid = newUUIDv4()
	}

	if _, writeErr := nk.StorageWrite(ctx, []*runtime.StorageWrite{buildAnalyticsUIDWrite(userID, uid)}); writeErr != nil {
		if winner := readAnalyticsUIDFromStorage(ctx, nk, userID); winner != "" {
			uid = winner
		} else if logger != nil {
			logger.Warn("EnsureAnalyticsUID OCC write failed: %v", writeErr)
		}
	}

	analyticsUIDCache.Store(userID, uid)
	return uid
}

// ResolveAnalyticsUID returns the severed telemetry identity for userID without hitting storage on warm sessions.
func ResolveAnalyticsUID(userID string) string {
	if isUnmappedAnalyticsActor(userID) {
		return userID
	}
	if cached, ok := analyticsUIDCache.Load(userID); ok {
		return cached
	}
	return EnsureAnalyticsUID(context.Background(), nil, telemetryNK, nil, userID)
}

// Wire-protocol whitelist. Must match client-side TelemetryEventTypes.cs.
var validEventTypes = map[string]bool{
	"match_started":        true,
	"match_abandoned":      true,
	"performance":          true,
	"performance_baseline": true,
	"performance_breach":   true,
	"crash":                true,
	"app_exit":             true,
	"session_start":        true,
	"session_end":          true,
	"ability_used":         true,
	"latency":              true,
	"social_event":         true,
	"user_feedback":        true,
	"non_fatal_error":      true,
	"onboarding_progress":  true,
	"shop_interaction":     true,
	"shop_viewed":          true,
	"matchmaking":          true,
	"store_review_prompted": true,
	"attribution_submitted": true,
	"item_equipped":         true,
	"server_error":          true,

	// Network Recovery & Resilience
	"network_ghost_socket_detected":   true,
	"network_snapshot_reconciliation": true,
	"network_partition_started":       true,
	"network_reconnect_attempt":       true,
	"network_match_salvaged":          true,
	"match_forfeit_grace_expired":     true,
	"match_forfeit_grace_cancelled":   true,
}

const retentionDays = 30

// Timestamp is client-provided; must be validated against server clock to prevent time-series corruption from mobile drift.
// Data is a raw JSON string for AOT compatibility; do not change to map[string]interface{}.
type TelemetryEvent struct {
	EventType   string  `json:"event_type"`
	Timestamp   float64 `json:"timestamp"`
	Data        string  `json:"data"`
	ClockSkewed bool    `json:"-"`
}

type TelemetryBatch struct {
	Events []TelemetryEvent `json:"events"`
}

// emitTelemetryRecord is the single wire-format choke point for all server and client telemetry logs.
func emitTelemetryRecord(logger runtime.Logger, analyticsUID, eventType string, timestamp float64, rawPayload string, clockSkewed bool) {
	scrubbed := scrubPayloadUserIDs(rawPayload)
	if scrubbed == "" || !json.Valid([]byte(scrubbed)) {
		scrubbed = "{}"
	}
	logger.WithField("payload", json.RawMessage(scrubbed)).
		WithField("event_type", eventType).
		WithField("timestamp", timestamp).
		WithField("user_id", analyticsUID).
		WithField("clock_skewed", clockSkewed).
		Info("telemetry_event")
}

// Bypasses the client whitelist for secure, server-authoritative events (e.g. iap_purchase, match_completed).
func EmitServerTelemetry(logger runtime.Logger, userID string, eventType string, payload interface{}) {
	payloadBytes, _ := json.Marshal(payload)
	emitTelemetryRecord(
		logger,
		ResolveAnalyticsUID(userID),
		eventType,
		float64(time.Now().UnixMilli())/1000.0,
		string(payloadBytes),
		false,
	)
}

// Atomic batch processing: Prevents a single malformed event from dropping the entire batch of valid metrics.
func RpcSubmitTelemetry(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	var batch TelemetryBatch
	if err := json.Unmarshal([]byte(payload), &batch); err != nil {
		logger.Error("Failed to unmarshal telemetry batch: %v", err)
		return "", errors.ErrUnmarshal
	}

	userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok {
		return "", errors.ErrNoUserIdFound
	}

	analyticsUID := EnsureAnalyticsUID(ctx, db, nk, logger, userID)

	for i := range batch.Events {
		event := &batch.Events[i]
		if err := validateTelemetryEvent(event); err != nil {
			logger.Warn("Invalid telemetry event %s: %v", event.EventType, err)
			continue
		}
		if err := processTelemetryEventWithUID(ctx, logger, db, nk, userID, analyticsUID, *event); err != nil {
			logger.Error("Failed to process telemetry event %s: %v", event.EventType, err)
		}
	}

	logger.Info("Processed %d telemetry events for analytics_uid %s", len(batch.Events), analyticsUID)
	return `{"success": true}`, nil
}

func validateTelemetryEvent(event *TelemetryEvent) error {
	if !validEventTypes[event.EventType] {
		return fmt.Errorf("invalid event type: %s", event.EventType)
	}

	now := time.Now().Unix()
	eventTime := int64(event.Timestamp)

	if eventTime < now-(retentionDays*24*60*60) || eventTime > now+3600 {
		// Ingestion Stamp pattern: Don't drop the telemetry, just fix the timestamp and flag it.
		event.Timestamp = float64(now)
		event.ClockSkewed = true
	}

	// Validate payload size (prevent abuse).
	if len(event.Data) > 10240 { // 10KB max
		return fmt.Errorf("event data too large: %d bytes (max: 10240)", len(event.Data))
	}

	return nil
}

func processTelemetryEvent(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, userID string, event TelemetryEvent) error {
	return processTelemetryEventWithUID(ctx, logger, db, nk, userID, EnsureAnalyticsUID(ctx, db, nk, logger, userID), event)
}

func scrubPayloadUserIDs(raw string) string {
	hasKey := false
	for _, k := range payloadUserIDKeys {
		if strings.Contains(raw, k) {
			hasKey = true
			break
		}
	}
	if !hasKey {
		return raw
	}
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return raw
	}
	mutated := false
	for _, k := range payloadUserIDKeys {
		if v, ok := m[k].(string); ok && !isUnmappedAnalyticsActor(v) {
			m[k] = ResolveAnalyticsUID(v)
			mutated = true
		}
	}
	if !mutated {
		return raw
	}
	b, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return string(b)
}

func processTelemetryEventWithUID(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, userID, analyticsUID string, event TelemetryEvent) error {
	if event.EventType == "session_start" {
		var startPayload struct {
			AttributionToken string `json:"attribution_token"`
		}
		if err := json.Unmarshal([]byte(event.Data), &startPayload); err == nil && startPayload.AttributionToken != "" {
			_ = EnqueueAttributionToken(ctx, logger, nk, userID, startPayload.AttributionToken, "ios")
		}
	}

	emitTelemetryRecord(logger, analyticsUID, event.EventType, event.Timestamp, event.Data, event.ClockSkewed)
	return nil
}
