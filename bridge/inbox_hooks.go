package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

// User interjections reach Claude the way its own CLI delivers a message typed mid-turn: between two steps. The
// bridge registers SDK hook callbacks in the CLI's `initialize` request — PostToolUse after every main-thread tool
// call, Stop when the turn would end — and on each callback asks the host (`_vantaloom/inbox/take`) for what the
// user sent meanwhile. A step hands it over as PostToolUse `additionalContext`; at the end it becomes a Stop
// `block` whose reason Claude reads and acts on, so the same turn continues. Sub-agent hooks (input.agent_id set)
// never take the inbox: the user wrote to the main agent.

const (
	hookCallbackInboxStep = "vtl_inbox_step"
	hookCallbackInboxEnd  = "vtl_inbox_end"
)

// initializeRequest is the CLI's one `initialize` control request for a freshly spawned process.
func (b *Bridge) initializeRequest() map[string]any {
	req := map[string]any{"subtype": "initialize"}
	if b.clientInbox.Load() {
		req["hooks"] = map[string]any{
			"PostToolUse": []map[string]any{{"hookCallbackIds": []string{hookCallbackInboxStep}}},
			"Stop":        []map[string]any{{"hookCallbackIds": []string{hookCallbackInboxEnd}}},
		}
	}
	return req
}

// startInitialize writes `initialize` right after spawn — hooks must be registered before the first prompt reaches
// the CLI — and leaves the reply (models, slash commands) on s.initReply for whoever needs it.
func (b *Bridge) startInitialize(s *claudeSession) {
	reqID := fmt.Sprintf("init_%d", b.reqSeq.Add(1))
	ch := make(chan controlReply, 1)
	s.mu.Lock()
	if s.controlWaiters == nil {
		s.controlWaiters = make(map[string]chan controlReply)
	}
	s.controlWaiters[reqID] = ch
	s.initReply = ch
	s.mu.Unlock()
	if err := s.writeJSONLine(map[string]any{"type": "control_request", "request_id": reqID, "request": b.initializeRequest()}); err != nil {
		s.mu.Lock()
		delete(s.controlWaiters, reqID)
		s.mu.Unlock()
		ch <- controlReply{isErr: true, errMsg: "write claude initialize: " + err.Error()}
	}
}

// awaitInitialize waits for the reply to startInitialize (nil when it failed or did not come in time).
func (s *claudeSession) awaitInitialize(ctx context.Context, timeout time.Duration) json.RawMessage {
	s.mu.Lock()
	ch := s.initReply
	s.mu.Unlock()
	if ch == nil {
		return nil
	}
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case rep := <-ch:
		if rep.isErr {
			fmt.Fprintf(os.Stderr, "[claude-code] initialize: %s\n", rep.errMsg)
			return nil
		}
		return rep.payload
	case <-ctx.Done():
		return nil
	case <-t.C:
		return nil
	}
}

// hookCallbackOutput answers one `hook_callback` control request.
func (b *Bridge) hookCallbackOutput(ctx context.Context, s *claudeSession, callbackID string, input json.RawMessage) map[string]any {
	var in struct {
		AgentID string `json:"agent_id"`
	}
	_ = json.Unmarshal(input, &in)
	if strings.TrimSpace(in.AgentID) != "" {
		return map[string]any{}
	}
	switch callbackID {
	case hookCallbackInboxStep:
		if text := b.takeInbox(ctx, s, "step"); text != "" {
			return map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": "PostToolUse", "additionalContext": text}}
		}
	case hookCallbackInboxEnd:
		if text := b.takeInbox(ctx, s, "end"); text != "" {
			return map[string]any{"decision": "block", "reason": text}
		}
	}
	return map[string]any{}
}

// takeInbox asks the host for what arrived while the turn runs. A failed fetch does not stop the turn (the items stay
// in the host's inbox and arrive at the next step or with the next turn); it is reported on stderr, which the host keeps.
func (b *Bridge) takeInbox(ctx context.Context, s *claudeSession, moment string) string {
	s.mu.Lock()
	running := s.activeTurn != nil
	s.mu.Unlock()
	if !running || !b.clientInbox.Load() {
		return ""
	}
	cCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var res acp.InboxTakeResult
	if err := b.acpPeer.Call(cCtx, acp.MethodVantaloomInboxTake, acp.InboxTakeParams{SessionID: s.id, Moment: moment}, &res); err != nil {
		fmt.Fprintf(os.Stderr, "[claude-code] inbox take (%s) failed: %v\n", moment, err)
		return ""
	}
	return strings.TrimSpace(res.Text)
}

func (b *Bridge) handleHookCallback(s *claudeSession, requestID string, rawLine []byte) {
	var env struct {
		Request struct {
			CallbackID string          `json:"callback_id"`
			Input      json.RawMessage `json:"input"`
		} `json:"request"`
	}
	_ = json.Unmarshal(rawLine, &env)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = s.writeJSONLine(map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "success",
			"request_id": requestID,
			"response":   b.hookCallbackOutput(ctx, s, env.Request.CallbackID, env.Request.Input),
		},
	})
}
