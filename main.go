package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/lib/pq"
	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto"
	_ "maunium.net/go/mautrix/crypto/goolm"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

type roomMeta struct {
	MemberCount int
	Name        string
	Encrypted   bool
	EncEvent    *event.EncryptionEventContent
	Members     []id.UserID
}

type apiStateStore struct {
	mu     sync.RWMutex
	client *mautrix.Client
	rooms  map[id.RoomID]*roomMeta
}

func newAPIStateStore(client *mautrix.Client) *apiStateStore {
	return &apiStateStore{
		client: client,
		rooms:  make(map[id.RoomID]*roomMeta),
	}
}

func (s *apiStateStore) updateRoomMeta(roomID id.RoomID, fn func(*roomMeta)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.rooms[roomID]
	if !ok {
		m = &roomMeta{}
		s.rooms[roomID] = m
	}
	fn(m)
}

func (s *apiStateStore) snapshotMeta(roomID id.RoomID) (int, string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if m, ok := s.rooms[roomID]; ok {
		return m.MemberCount, m.Name
	}
	return 0, ""
}

func (s *apiStateStore) IsEncrypted(ctx context.Context, roomID id.RoomID) (bool, error) {
	ev, err := s.GetEncryptionEvent(ctx, roomID)
	if err != nil {
		return false, err
	}
	return ev != nil, nil
}

func (s *apiStateStore) GetEncryptionEvent(ctx context.Context, roomID id.RoomID) (*event.EncryptionEventContent, error) {
	s.mu.RLock()
	if m, ok := s.rooms[roomID]; ok && m.EncEvent != nil {
		ev := m.EncEvent
		s.mu.RUnlock()
		return ev, nil
	}
	s.mu.RUnlock()

	var content event.EncryptionEventContent
	err := s.client.StateEvent(ctx, roomID, event.StateEncryption, "", &content)
	if err != nil {
		if errors.Is(err, mautrix.MNotFound) {
			return nil, nil
		}
		var httpErr mautrix.HTTPError
		if errors.As(err, &httpErr) && httpErr.Response != nil && httpErr.Response.StatusCode == http.StatusNotFound {
			return nil, nil
		}
		return nil, nil
	}
	if content.Algorithm == "" {
		return nil, nil
	}
	s.updateRoomMeta(roomID, func(m *roomMeta) {
		m.Encrypted = true
		m.EncEvent = &content
	})
	return &content, nil
}

func (s *apiStateStore) GetHistoryVisibility(ctx context.Context, roomID id.RoomID) (*event.HistoryVisibilityEventContent, error) {
	return &event.HistoryVisibilityEventContent{HistoryVisibility: event.HistoryVisibilityShared}, nil
}

func (s *apiStateStore) FindSharedRooms(ctx context.Context, userID id.UserID) ([]id.RoomID, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var shared []id.RoomID
	for rid, m := range s.rooms {
		if !m.Encrypted {
			continue
		}
		for _, member := range m.Members {
			if member == userID {
				shared = append(shared, rid)
				break
			}
		}
	}
	return shared, nil
}

const maxSyncRetryAttempts = 5

type agentSession struct {
	mu              sync.Mutex
	userID          id.UserID
	deviceID        id.DeviceID
	accessToken     string
	client          *mautrix.Client
	store           *crypto.SQLCryptoStore
	state           *apiStateStore
	mach            *crypto.OlmMachine
	crossSigned     bool
	inviteFailures  map[id.RoomID]int
	decryptFailures map[id.EventID]int
}

type sidecarServer struct {
	homeserverURL   string
	secret          string
	pickleKey       []byte
	autoJoinInvites bool
	db              *dbutil.Database
	log             zerolog.Logger

	upgradeOnce sync.Once
	upgradeErr  error

	mu       sync.Mutex
	sessions map[string]*agentSession
}

func (srv *sidecarServer) ensureCrossSigning(ctx context.Context, sess *agentSession) {
	if sess.crossSigned {
		return
	}
	subLog := srv.log.With().Str("user_id", string(sess.userID)).Str("device_id", string(sess.deviceID)).Logger()
	if pubKeys, pkErr := sess.mach.GetOwnCrossSigningPublicKeys(ctx); pkErr == nil && pubKeys != nil {
		sess.crossSigned = true
		return
	}
	uia := func(res *mautrix.RespUserInteractive) any {
		return map[string]any{"type": "m.login.dummy", "session": res.Session}
	}
	if _, _, csErr := sess.mach.GenerateAndUploadCrossSigningKeys(ctx, uia, ""); csErr != nil {
		subLog.Warn().Err(csErr).Msg("cross-signing key upload returned warning; will retry")
		return
	}
	if signErr := sess.mach.SignOwnDevice(ctx, sess.mach.OwnIdentity()); signErr != nil {
		subLog.Warn().Err(signErr).Msg("SignOwnDevice returned warning; will retry")
		return
	}
	if mkErr := sess.mach.SignOwnMasterKey(ctx); mkErr != nil {
		subLog.Warn().Err(mkErr).Msg("SignOwnMasterKey returned warning")
	}
	sess.crossSigned = true
	subLog.Info().Msg("generated cross-signing keys and self-signed device")
}

func (srv *sidecarServer) ensureSession(ctx context.Context, userIDStr, accessToken, deviceIDStr string) (*agentSession, error) {
	userIDStr = strings.TrimSpace(userIDStr)
	accessToken = strings.TrimSpace(accessToken)
	if userIDStr == "" || accessToken == "" {
		return nil, errors.New("user_id and access_token are required")
	}

	srv.mu.Lock()
	if existing, ok := srv.sessions[userIDStr]; ok {
		if existing.accessToken == accessToken {
			srv.mu.Unlock()
			return existing, nil
		}
	}
	srv.mu.Unlock()

	client, err := mautrix.NewClient(srv.homeserverURL, id.UserID(userIDStr), accessToken)
	if err != nil {
		return nil, fmt.Errorf("create mautrix client: %w", err)
	}
	if deviceIDStr == "" {
		who, err := client.Whoami(ctx)
		if err != nil {
			return nil, fmt.Errorf("whoami failed: %w", err)
		}
		deviceIDStr = string(who.DeviceID)
	}
	client.DeviceID = id.DeviceID(deviceIDStr)

	subLog := srv.log.With().Str("user_id", userIDStr).Str("device_id", deviceIDStr).Logger()
	cryptoStore := crypto.NewSQLCryptoStore(
		srv.db,
		dbutil.ZeroLogger(subLog),
		userIDStr, // accountID isolates keys per Matrix user in the shared Postgres DB
		client.DeviceID,
		srv.pickleKey,
	)
	srv.upgradeOnce.Do(func() {
		srv.upgradeErr = cryptoStore.DB.Upgrade(ctx)
	})
	if srv.upgradeErr != nil {
		return nil, fmt.Errorf("crypto store upgrade: %w", srv.upgradeErr)
	}
	stateStore := newAPIStateStore(client)
	mach := crypto.NewOlmMachine(client, &subLog, cryptoStore, stateStore)
	mach.SendKeysMinTrust = id.TrustStateUnset
	mach.AllowKeyShare = func(ctx context.Context, device *id.Device, info event.RequestedKeyInfo) *crypto.KeyShareRejection {
		return nil
	}
	if err := mach.Load(ctx); err != nil {
		return nil, fmt.Errorf("olm machine load: %w", err)
	}
	if err := mach.ShareKeys(ctx, 0); err != nil {
		subLog.Warn().Err(err).Msg("initial ShareKeys returned warning")
	}

	sess := &agentSession{
		userID:          id.UserID(userIDStr),
		deviceID:        client.DeviceID,
		accessToken:     accessToken,
		client:          client,
		store:           cryptoStore,
		state:           stateStore,
		mach:            mach,
		inviteFailures:  make(map[id.RoomID]int),
		decryptFailures: make(map[id.EventID]int),
	}
	srv.ensureCrossSigning(ctx, sess)

	srv.mu.Lock()
	srv.sessions[userIDStr] = sess
	srv.mu.Unlock()
	return sess, nil
}

type syncReq struct {
	UserID          string `json:"user_id"`
	AccessToken     string `json:"access_token"`
	DeviceID        string `json:"device_id"`
	Since           string `json:"since"`
	AutoJoinInvites *bool  `json:"auto_join_invites,omitempty"`
}

type normalizedEvent struct {
	EventID         string `json:"event_id"`
	RoomID          string `json:"room_id"`
	Sender          string `json:"sender"`
	SenderName      string `json:"sender_name"`
	Body            string `json:"body"`
	OriginServerTS  int64  `json:"origin_server_ts"`
	RoomMemberCount int    `json:"room_member_count"`
	RoomName        string `json:"room_name"`
	IsDirectMention bool   `json:"is_direct_mention"`
	InReplyToID     string `json:"in_reply_to_id,omitempty"`
	SenderIsBot     bool   `json:"sender_is_bot,omitempty"`
	WasEncrypted    bool   `json:"was_encrypted"`
}

type pendingInvite struct {
	RoomID      string `json:"room_id"`
	Inviter     string `json:"inviter"`
	RoomName    string `json:"room_name"`
	IsEncrypted bool   `json:"is_encrypted"`
}

type syncResp struct {
	NextBatch string            `json:"next_batch"`
	Events    []normalizedEvent `json:"events"`
	Invites   []pendingInvite   `json:"invites,omitempty"`
}

type sendReq struct {
	UserID       string         `json:"user_id"`
	AccessToken  string         `json:"access_token"`
	DeviceID     string         `json:"device_id"`
	RoomID       string         `json:"room_id"`
	Body         string         `json:"body"`
	InReplyToID  string         `json:"in_reply_to_id"`
	ExtraContent map[string]any `json:"extra_content,omitempty"`
}

type joinReq struct {
	UserID        string `json:"user_id"`
	AccessToken   string `json:"access_token"`
	DeviceID      string `json:"device_id"`
	RoomID        string `json:"room_id"`
	BackfillLimit int    `json:"backfill_limit,omitempty"`
}

type joinResp struct {
	RoomID          string            `json:"room_id"`
	RoomName        string            `json:"room_name"`
	RoomMemberCount int               `json:"room_member_count"`
	Encrypted       bool              `json:"encrypted"`
	Events          []normalizedEvent `json:"events,omitempty"`
}

type reactReq struct {
	UserID        string `json:"user_id"`
	AccessToken   string `json:"access_token"`
	DeviceID      string `json:"device_id"`
	RoomID        string `json:"room_id"`
	TargetEventID string `json:"target_event_id"`
	Emoji         string `json:"emoji"`
}

func isDirectMention(msg *event.MessageEventContent, selfUserID id.UserID) bool {
	if msg == nil {
		return false
	}
	selfLower := strings.ToLower(string(selfUserID))
	if msg.Mentions != nil {
		for _, uid := range msg.Mentions.UserIDs {
			if strings.ToLower(string(uid)) == selfLower {
				return true
			}
		}
	}
	bodyLower := strings.ToLower(msg.Body)
	if strings.Contains(bodyLower, selfLower) {
		return true
	}
	localpart := strings.TrimPrefix(selfLower, "@")
	if idx := strings.Index(localpart, ":"); idx > 0 {
		localpart = localpart[:idx]
	}
	if localpart != "" {
		re := regexp.MustCompile(`(?i)(^|[^a-z0-9_])@?` + regexp.QuoteMeta(localpart) + `\b`)
		if re.MatchString(bodyLower) {
			return true
		}
	}
	return false
}

func extractInReplyTo(msg *event.MessageEventContent) string {
	if msg == nil || msg.RelatesTo == nil || msg.RelatesTo.InReplyTo == nil {
		return ""
	}
	return strings.TrimSpace(string(msg.RelatesTo.InReplyTo.EventID))
}

func detectSenderIsBot(ev *event.Event, msg *event.MessageEventContent) bool {
	if msg != nil && msg.MsgType == event.MsgNotice {
		return true
	}
	if ev != nil && ev.Content.Raw != nil {
		if v, ok := ev.Content.Raw["org.glassreef.bot"].(bool); ok && v {
			return true
		}
		if v, ok := ev.Content.Raw["sender_is_bot"].(bool); ok && v {
			return true
		}
	}
	if ev != nil {
		lp := strings.ToLower(senderLocalpart(ev.Sender))
		if strings.HasSuffix(lp, "bot") || strings.HasSuffix(lp, "_bot") || strings.HasSuffix(lp, "-bot") {
			return true
		}
	}
	return false
}

func senderLocalpart(sender id.UserID) string {
	s := strings.TrimPrefix(string(sender), "@")
	if idx := strings.Index(s, ":"); idx > 0 {
		return s[:idx]
	}
	return s
}

func extractPendingInvite(roomID id.RoomID, invited *mautrix.SyncInvitedRoom, selfUserID id.UserID) pendingInvite {
	inv := pendingInvite{RoomID: string(roomID)}
	if invited == nil {
		return inv
	}
	for _, st := range invited.State.Events {
		if st == nil {
			continue
		}
		switch st.Type {
		case event.StateRoomName:
			_ = st.Content.ParseRaw(st.Type)
			if nameEv := st.Content.AsRoomName(); nameEv != nil && strings.TrimSpace(nameEv.Name) != "" {
				inv.RoomName = strings.TrimSpace(nameEv.Name)
			} else if st.Content.Raw != nil {
				if rawName, ok := st.Content.Raw["name"].(string); ok && strings.TrimSpace(rawName) != "" {
					inv.RoomName = strings.TrimSpace(rawName)
				}
			}
		case event.StateEncryption:
			inv.IsEncrypted = true
		case event.StateMember:
			if st.StateKey != nil && strings.EqualFold(*st.StateKey, string(selfUserID)) && st.Sender != "" {
				inv.Inviter = string(st.Sender)
			} else if inv.Inviter == "" && st.Sender != "" && !strings.EqualFold(string(st.Sender), string(selfUserID)) {
				inv.Inviter = string(st.Sender)
			}
		}
	}
	return inv
}

func buildMessagePayload(body, inReplyToID string, extra map[string]any) map[string]any {
	payload := make(map[string]any, len(extra)+3)
	for k, v := range extra {
		if k == "msgtype" || k == "body" || k == "m.relates_to" {
			continue
		}
		payload[k] = v
	}
	payload["msgtype"] = string(event.MsgText)
	payload["body"] = strings.TrimSpace(body)
	if replyID := strings.TrimSpace(inReplyToID); replyID != "" {
		payload["m.relates_to"] = map[string]any{
			"m.in_reply_to": map[string]any{
				"event_id": replyID,
			},
		}
	}
	return payload
}

func (srv *sidecarServer) refreshRoomMembers(ctx context.Context, sess *agentSession, roomID id.RoomID) ([]id.UserID, error) {
	joined, err := sess.client.JoinedMembers(ctx, roomID)
	if err != nil {
		return nil, err
	}
	members := make([]id.UserID, 0, len(joined.Joined))
	for uid := range joined.Joined {
		members = append(members, uid)
	}
	sess.state.updateRoomMeta(roomID, func(m *roomMeta) {
		m.Members = members
		m.MemberCount = len(members)
	})
	return members, nil
}

func (srv *sidecarServer) refreshRoomName(ctx context.Context, sess *agentSession, roomID id.RoomID) string {
	_, existing := sess.state.snapshotMeta(roomID)
	if existing != "" {
		return existing
	}
	var content event.RoomNameEventContent
	if err := sess.client.StateEvent(ctx, roomID, event.StateRoomName, "", &content); err == nil {
		name := strings.TrimSpace(content.Name)
		if name != "" {
			sess.state.updateRoomMeta(roomID, func(m *roomMeta) {
				m.Name = name
			})
			return name
		}
	}
	return ""
}

func (srv *sidecarServer) checkAuth(r *http.Request) bool {
	if srv.secret == "" {
		return false
	}
	got := r.Header.Get("X-Matrix-E2EE-Secret")
	return subtle.ConstantTimeCompare([]byte(got), []byte(srv.secret)) == 1
}

func isRetryableMatrixErr(err error) bool {
	if err == nil {
		return false
	}
	var httpErr mautrix.HTTPError
	if errors.As(err, &httpErr) && httpErr.Response != nil {
		code := httpErr.Response.StatusCode
		if code >= 400 && code < 500 && code != http.StatusRequestTimeout && code != http.StatusTooManyRequests {
			return false
		}
	}
	return true
}

func recordSyncRetryFailure[K comparable](failures map[K]int, key K, retryable bool, maxAttempts int) (bool, int) {
	attempts := failures[key] + 1
	failures[key] = attempts
	if !retryable || attempts >= maxAttempts {
		return false, attempts
	}
	return true, attempts
}

func loadRuntimeSecrets(getenv func(string) string) ([]byte, string, error) {
	allowDev := strings.EqualFold(strings.TrimSpace(getenv("ALLOW_INSECURE_DEV_SECRETS")), "true")
	pickleSeed := strings.TrimSpace(getenv("MATRIX_E2EE_PICKLE_KEY"))
	secret := strings.TrimSpace(getenv("MATRIX_E2EE_SECRET"))

	if pickleSeed == "" {
		if !allowDev {
			return nil, "", errors.New("MATRIX_E2EE_PICKLE_KEY is required")
		}
		pickleSeed = "dev-matrix-e2ee-pickle-key"
	}
	if secret == "" && !allowDev {
		return nil, "", errors.New("MATRIX_E2EE_SECRET is required")
	}
	sum := sha256.Sum256([]byte(pickleSeed))
	return sum[:], secret, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (srv *sidecarServer) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":            "ok",
		"service":           "matrix-e2ee",
		"auto_join_invites": srv.autoJoinInvites,
	})
}

func (srv *sidecarServer) decryptAndNormalize(
	ctx context.Context,
	sess *agentSession,
	roomID id.RoomID,
	ev *event.Event,
	memberCount int,
	roomName string,
	trackRetry bool,
) (*normalizedEvent, bool) {
	if ev == nil {
		return nil, false
	}
	ev.RoomID = roomID
	wasEncrypted := false
	targetEv := ev
	if ev.Type == event.EventEncrypted {
		_ = ev.Content.ParseRaw(event.EventEncrypted)
		decrypted, err := sess.mach.DecryptMegolmEvent(ctx, ev)
		if err != nil {
			if trackRetry {
				hold, attempts := recordSyncRetryFailure(
					sess.decryptFailures,
					ev.ID,
					true,
					maxSyncRetryAttempts,
				)
				if hold {
					srv.log.Warn().Err(err).Str("room_id", string(roomID)).Str("event_id", string(ev.ID)).Int("attempt", attempts).Msg("failed to decrypt Megolm event; will retry")
					return nil, true
				}
				delete(sess.decryptFailures, ev.ID)
				srv.log.Error().Err(err).Str("room_id", string(roomID)).Str("event_id", string(ev.ID)).Int("attempts", attempts).Msg("giving up on decrypting Megolm event")
			}
			return nil, false
		}
		if trackRetry {
			delete(sess.decryptFailures, ev.ID)
		}
		wasEncrypted = true
		targetEv = decrypted
	}
	if targetEv.Type != event.EventMessage {
		return nil, false
	}
	if targetEv.Sender == sess.userID {
		return nil, false
	}
	_ = targetEv.Content.ParseRaw(event.EventMessage)
	msg := targetEv.Content.AsMessage()
	if msg == nil || msg.MsgType == event.MsgNotice {
		return nil, false
	}
	body := strings.TrimSpace(msg.Body)
	if body == "" {
		return nil, false
	}
	return &normalizedEvent{
		EventID:         string(ev.ID),
		RoomID:          string(roomID),
		Sender:          string(targetEv.Sender),
		SenderName:      senderLocalpart(targetEv.Sender),
		Body:            body,
		OriginServerTS:  targetEv.Timestamp,
		RoomMemberCount: memberCount,
		RoomName:        roomName,
		IsDirectMention: isDirectMention(msg, sess.userID),
		InReplyToID:     extractInReplyTo(msg),
		SenderIsBot:     detectSenderIsBot(targetEv, msg),
		WasEncrypted:    wasEncrypted,
	}, false
}

func (srv *sidecarServer) handleSync(w http.ResponseWriter, r *http.Request) {
	if !srv.checkAuth(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	var req syncReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()

	sess, err := srv.ensureSession(ctx, req.UserID, req.AccessToken, req.DeviceID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	sess.mu.Lock()
	defer sess.mu.Unlock()

	if !sess.crossSigned {
		srv.ensureCrossSigning(ctx, sess)
	}

	resp, err := sess.client.SyncRequest(ctx, 0, req.Since, "", false, "")
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": fmt.Sprintf("sync failed: %v", err)})
		return
	}

	// Process to-device Olm m.room_key events and upload OTKs if low
	sess.mach.ProcessSyncResponse(ctx, resp, req.Since)

	holdBatch := false
	autoJoin := srv.autoJoinInvites
	if req.AutoJoinInvites != nil {
		autoJoin = *req.AutoJoinInvites
	}

	outInvites := make([]pendingInvite, 0, len(resp.Rooms.Invite))
	for roomID, invited := range resp.Rooms.Invite {
		if autoJoin {
			if _, err := sess.client.JoinRoomByID(ctx, roomID); err != nil {
				hold, attempts := recordSyncRetryFailure(
					sess.inviteFailures,
					roomID,
					isRetryableMatrixErr(err),
					maxSyncRetryAttempts,
				)
				if hold {
					holdBatch = true
					srv.log.Warn().Err(err).Str("room_id", string(roomID)).Int("attempt", attempts).Msg("failed to auto-join invited room; will retry")
				} else {
					srv.log.Error().Err(err).Str("room_id", string(roomID)).Int("attempts", attempts).Msg("giving up on auto-joining invited room")
					if len(sess.inviteFailures) > 512 {
						clear(sess.inviteFailures)
					}
				}
			} else {
				delete(sess.inviteFailures, roomID)
			}
		} else {
			outInvites = append(outInvites, extractPendingInvite(roomID, invited, sess.userID))
		}
	}

	outEvents := make([]normalizedEvent, 0)
	seen := make(map[id.EventID]struct{})

	for roomID, joined := range resp.Rooms.Join {
		membershipChanged := false
		for _, st := range joined.State.Events {
			if st.Type == event.StateMember {
				membershipChanged = true
				break
			}
		}
		if !membershipChanged {
			for _, tl := range joined.Timeline.Events {
				if tl != nil && tl.Type == event.StateMember {
					membershipChanged = true
					break
				}
			}
		}
		// Cache summary member count & state events (encryption + room name)
		sess.state.updateRoomMeta(roomID, func(m *roomMeta) {
			if joined.Summary.JoinedMemberCount != nil && *joined.Summary.JoinedMemberCount > 0 {
				m.MemberCount = *joined.Summary.JoinedMemberCount
			} else if membershipChanged {
				m.MemberCount = 0
			}
			for _, st := range joined.State.Events {
				if st.Type == event.StateRoomName {
					_ = st.Content.ParseRaw(st.Type)
					if nameEv := st.Content.AsRoomName(); nameEv != nil && strings.TrimSpace(nameEv.Name) != "" {
						m.Name = strings.TrimSpace(nameEv.Name)
					}
				} else if st.Type == event.StateEncryption {
					_ = st.Content.ParseRaw(st.Type)
					if encEv := st.Content.AsEncryption(); encEv != nil && encEv.Algorithm != "" {
						m.Encrypted = true
						m.EncEvent = encEv
					}
				}
			}
		})

		memberCount, roomName := sess.state.snapshotMeta(roomID)
		if memberCount == 0 {
			if members, err := srv.refreshRoomMembers(ctx, sess, roomID); err == nil {
				memberCount = len(members)
			} else {
				srv.log.Warn().Err(err).Str("room_id", string(roomID)).Msg("failed to refresh joined room members")
			}
		}

		for _, ev := range joined.Timeline.Events {
			if ev == nil {
				continue
			}
			if _, dup := seen[ev.ID]; dup {
				continue
			}
			norm, hold := srv.decryptAndNormalize(ctx, sess, roomID, ev, memberCount, roomName, true)
			if hold {
				holdBatch = true
				continue
			}
			if norm == nil {
				continue
			}
			seen[ev.ID] = struct{}{}
			outEvents = append(outEvents, *norm)
		}
	}

	nextBatch := resp.NextBatch
	if holdBatch {
		nextBatch = req.Since
	}
	writeJSON(w, http.StatusOK, syncResp{
		NextBatch: nextBatch,
		Events:    outEvents,
		Invites:   outInvites,
	})
}

func (srv *sidecarServer) handleJoin(w http.ResponseWriter, r *http.Request) {
	if !srv.checkAuth(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	var req joinReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	roomTarget := strings.TrimSpace(req.RoomID)
	if roomTarget == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "room_id is required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()

	sess, err := srv.ensureSession(ctx, req.UserID, req.AccessToken, req.DeviceID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	sess.mu.Lock()
	defer sess.mu.Unlock()

	if !sess.crossSigned {
		srv.ensureCrossSigning(ctx, sess)
	}

	joined, err := sess.client.JoinRoom(ctx, roomTarget, nil)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": fmt.Sprintf("join room failed: %v", err)})
		return
	}
	roomID := joined.RoomID
	if roomID == "" {
		roomID = id.RoomID(roomTarget)
	}

	members, err := srv.refreshRoomMembers(ctx, sess, roomID)
	memberCount := len(members)
	if err != nil {
		srv.log.Warn().Err(err).Str("room_id", string(roomID)).Msg("failed to refresh joined members after join")
	}
	roomName := srv.refreshRoomName(ctx, sess, roomID)
	isEnc, _ := sess.state.IsEncrypted(ctx, roomID)
	if err := sess.mach.ShareKeys(ctx, 0); err != nil {
		srv.log.Warn().Err(err).Str("room_id", string(roomID)).Msg("ShareKeys after join returned warning")
	}

	limit := req.BackfillLimit
	if limit <= 0 {
		limit = 10
	}
	if limit > 50 {
		limit = 50
	}

	backfillEvents := make([]normalizedEvent, 0)
	if msgs, err := sess.client.Messages(ctx, roomID, "", "", mautrix.DirectionBackward, nil, limit); err == nil && msgs != nil {
		for i := len(msgs.Chunk) - 1; i >= 0; i-- {
			norm, _ := srv.decryptAndNormalize(ctx, sess, roomID, msgs.Chunk[i], memberCount, roomName, false)
			if norm != nil {
				backfillEvents = append(backfillEvents, *norm)
			}
		}
	}

	writeJSON(w, http.StatusOK, joinResp{
		RoomID:          string(roomID),
		RoomName:        roomName,
		RoomMemberCount: memberCount,
		Encrypted:       isEnc,
		Events:          backfillEvents,
	})
}

func (srv *sidecarServer) sendRoomEvent(ctx context.Context, sess *agentSession, roomID id.RoomID, evType event.Type, content any) (*mautrix.RespSendEvent, bool, error) {
	isEnc, _ := sess.state.IsEncrypted(ctx, roomID)
	if !isEnc {
		resp, err := sess.client.SendMessageEvent(ctx, roomID, evType, content)
		return resp, false, err
	}

	members, err := srv.refreshRoomMembers(ctx, sess, roomID)
	if err != nil {
		return nil, true, fmt.Errorf("fetch joined members for encryption: %w", err)
	}
	encrypted, err := sess.mach.EncryptMegolmEvent(ctx, roomID, evType, content)
	if errors.Is(err, crypto.SessionExpired) || errors.Is(err, crypto.SessionNotShared) || errors.Is(err, crypto.NoGroupSession) {
		if shareErr := sess.mach.ShareGroupSession(ctx, roomID, members); shareErr != nil {
			return nil, true, fmt.Errorf("share group session: %w", shareErr)
		}
		encrypted, err = sess.mach.EncryptMegolmEvent(ctx, roomID, evType, content)
	}
	if err != nil {
		return nil, true, fmt.Errorf("encrypt megolm event: %w", err)
	}
	resp, err := sess.client.SendMessageEvent(ctx, roomID, event.EventEncrypted, encrypted)
	return resp, true, err
}

func (srv *sidecarServer) handleSend(w http.ResponseWriter, r *http.Request) {
	if !srv.checkAuth(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	var req sendReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()

	sess, err := srv.ensureSession(ctx, req.UserID, req.AccessToken, req.DeviceID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	sess.mu.Lock()
	defer sess.mu.Unlock()

	var content any
	if len(req.ExtraContent) > 0 {
		content = buildMessagePayload(req.Body, req.InReplyToID, req.ExtraContent)
	} else {
		msg := &event.MessageEventContent{
			MsgType: event.MsgText,
			Body:    strings.TrimSpace(req.Body),
		}
		if strings.TrimSpace(req.InReplyToID) != "" {
			msg.RelatesTo = &event.RelatesTo{
				InReplyTo: &event.InReplyTo{EventID: id.EventID(strings.TrimSpace(req.InReplyToID))},
			}
		}
		content = msg
	}
	resp, encrypted, err := srv.sendRoomEvent(ctx, sess, id.RoomID(req.RoomID), event.EventMessage, content)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"event_id":  string(resp.EventID),
		"room_id":   req.RoomID,
		"encrypted": encrypted,
	})
}

func (srv *sidecarServer) handleReact(w http.ResponseWriter, r *http.Request) {
	if !srv.checkAuth(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	var req reactReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()

	sess, err := srv.ensureSession(ctx, req.UserID, req.AccessToken, req.DeviceID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	sess.mu.Lock()
	defer sess.mu.Unlock()

	content := &event.ReactionEventContent{
		RelatesTo: event.RelatesTo{
			Type:    event.RelAnnotation,
			EventID: id.EventID(req.TargetEventID),
			Key:     req.Emoji,
		},
	}
	resp, encrypted, err := srv.sendRoomEvent(ctx, sess, id.RoomID(req.RoomID), event.EventReaction, content)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"event_id":  string(resp.EventID),
		"room_id":   req.RoomID,
		"encrypted": encrypted,
	})
}

func main() {
	log := zerolog.New(os.Stdout).With().Timestamp().Logger()

	homeserverURL := strings.TrimRight(os.Getenv("MATRIX_HOMESERVER_URL"), "/")
	if homeserverURL == "" {
		homeserverURL = strings.TrimRight(os.Getenv("TUWUNEL_BASE_URL"), "/")
	}
	if homeserverURL == "" {
		homeserverURL = "http://tuwunel:6167"
	}
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		log.Fatal().Msg("DATABASE_URL is required")
	}
	pickleKey, secret, err := loadRuntimeSecrets(os.Getenv)
	if err != nil {
		log.Fatal().Err(err).Msg("missing required security configuration")
	}
	autoJoin := strings.EqualFold(strings.TrimSpace(os.Getenv("AUTO_JOIN_INVITES")), "true")
	port := os.Getenv("PORT")
	if port == "" {
		port = "8092"
	}

	crypto.PostgresArrayWrapper = pq.Array
	rawDB, err := sql.Open("postgres", dbURL)
	if err != nil {
		log.Fatal().Err(err).Msg("failed to open postgres")
	}
	if err := rawDB.Ping(); err != nil {
		log.Fatal().Err(err).Msg("failed to ping postgres")
	}
	db, err := dbutil.NewWithDB(rawDB, "postgres")
	if err != nil {
		log.Fatal().Err(err).Msg("failed to wrap postgres with dbutil")
	}

	srv := &sidecarServer{
		homeserverURL:   homeserverURL,
		secret:          secret,
		pickleKey:       pickleKey,
		autoJoinInvites: autoJoin,
		db:              db,
		log:             log,
		sessions:        make(map[string]*agentSession),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", srv.handleHealth)
	mux.HandleFunc("POST /internal/sync", srv.handleSync)
	mux.HandleFunc("POST /internal/send", srv.handleSend)
	mux.HandleFunc("POST /internal/join", srv.handleJoin)
	mux.HandleFunc("POST /internal/react", srv.handleReact)

	log.Info().Str("port", port).Str("homeserver", homeserverURL).Bool("auto_join_invites", autoJoin).Msg("starting matrix-e2ee sidecar")
	if err := http.ListenAndServe(":"+port, mux); err != nil {
		log.Fatal().Err(err).Msg("http server exited")
	}
}
