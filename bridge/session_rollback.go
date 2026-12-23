package bridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"vantaloom.dev/sdk/go/acp"
)

// Where a round stands in the CLI's session, so that a retry or a rollback goes back there in Claude Code's own
// session instead of starting over from the host's digest of the history.
//
// Every round is noted when it starts, whatever becomes of it: a failed or stopped round is the one people retry.
// The position is the last message the CLI had by then (claudeSession.head): an assistant message, a tool result, or what
// a compaction left behind.

const methodSessionRollback = "session/rollback"

type sessionRollbackParams struct {
	SessionID       string   `json:"sessionId"`
	RoundID         string   `json:"roundId"`
	Inclusive       bool     `json:"inclusive"`
	RemainingRounds int      `json:"remainingRounds"`
	DroppedTurns    int      `json:"droppedTurns"`
	KeptRoundIDs    []string `json:"keptRoundIds,omitempty"`
}

type sessionRollbackResult struct {
	Handled bool `json:"handled"`
}

// sessionPosition is a point in the CLI's session. compactions counts the ones before it: the CLI only resumes at
// messages after the last one, an earlier point needs a copy of the session file that ends there.
type sessionPosition struct {
	uuid        string // "": before the session's first message
	compactions int
}

type claudeRoundAnchor struct {
	roundID string
	before  sessionPosition
}

// noteHead moves the session's position to a message of the main thread.
func (s *claudeSession) noteHead(uuid string) {
	if uuid = strings.TrimSpace(uuid); uuid == "" {
		return
	}
	s.mu.Lock()
	s.head.uuid = uuid
	s.mu.Unlock()
}

// noteRoundStartLocked remembers where the round begins.
func (s *claudeSession) noteRoundStartLocked(roundID string) {
	if roundID != "" {
		s.roundAnchors = append(s.roundAnchors, claudeRoundAnchor{roundID: roundID, before: s.head})
	}
}

// positionOf is the point a rollback goes back to, and the rounds that stay before it.
func (s *claudeSession) positionOf(roundID string, inclusive bool) (sessionPosition, []claudeRoundAnchor, bool) {
	for i := len(s.roundAnchors) - 1; i >= 0; i-- {
		if s.roundAnchors[i].roundID != roundID {
			continue
		}
		if inclusive {
			return s.roundAnchors[i].before, s.roundAnchors[:i], true
		}
		if i+1 < len(s.roundAnchors) {
			return s.roundAnchors[i+1].before, s.roundAnchors[:i+1], true
		}
		return s.head, s.roundAnchors, true
	}
	return sessionPosition{}, nil, false
}

func (b *Bridge) registerRollback() {
	b.acpPeer.Handle(methodSessionRollback, func(_ context.Context, raw json.RawMessage) (any, error) {
		var p sessionRollbackParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
		s := b.getSession(p.SessionID)
		if s == nil {
			return sessionRollbackResult{}, nil
		}
		handled, err := b.rollBack(s, strings.TrimSpace(p.RoundID), p.Inclusive, p.RemainingRounds)
		if err != nil {
			return nil, &acp.RPCError{Code: acp.CodeInternalError, Message: err.Error()}
		}
		return sessionRollbackResult{Handled: handled}, nil
	})
}

// rollBack takes the session back to where a round started (or ended). false: the CLI cannot go there by itself and
// the host starts a new session from its own history.
func (b *Bridge) rollBack(s *claudeSession, roundID string, inclusive bool, remainingRounds int) (bool, error) {
	s.mu.Lock()
	if s.activeTurn != nil {
		s.mu.Unlock()
		return false, errors.New("cannot rollback while turn is active")
	}
	target, kept, found := s.positionOf(roundID, inclusive)
	cliID, compactions := s.cliSessionID, s.head.compactions
	s.mu.Unlock()
	if !found || cliID == "" {
		return false, nil
	}
	if target.uuid == "" && remainingRounds > 0 {
		return false, nil // the rounds that stay were told to this session by the host, inside the round that goes
	}
	folded := target.uuid != "" && target.compactions < compactions
	if folded && b.opts.OfficialTrack {
		return false, nil // the user's own ~/.claude: no session files are written there
	}
	s.stopProcess() // first: the CLI still writes to its session file
	b.endLostTasks(s)
	if folded {
		copyID := newClaudeSessionUUID()
		if err := cutSessionCopy(b.sessionConfigDir(), cliID, target.uuid, copyID); err != nil {
			return false, fmt.Errorf("go back to before the compaction: %w", err)
		}
		cliID = copyID
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.head = target
	s.roundAnchors = append([]claudeRoundAnchor(nil), kept...)
	s.resumeAtUUID = target.uuid
	s.cliSessionID = cliID
	if target.uuid == "" {
		s.cliSessionID = "" // before the first round: the next prompt starts a new session
	}
	return true, nil
}

// sessionConfigDir is the config directory this bridge's CLI runs on (it inherits the bridge's environment).
func (b *Bridge) sessionConfigDir() string {
	home, _ := os.UserHomeDir()
	return claudeConfigDirFrom(os.Environ(), home)
}

// sessionFile is the CLI's file of a session: projects/<folder>/<id>.jsonl ("" when the CLI has not written it, which
// it does with the first prompt).
func sessionFile(cfgDir, id string) string {
	hits, _ := filepath.Glob(filepath.Join(cfgDir, "projects", "*", id+".jsonl"))
	if len(hits) == 0 {
		return ""
	}
	return hits[0]
}

// cutSessionCopy writes the session as it was at a message: a copy of its file, under a new id, up to that message.
// The file only ever grows, so its beginning is exactly what the CLI had then.
func cutSessionCopy(cfgDir, id, atUUID, copyID string) error {
	src := sessionFile(cfgDir, id)
	if src == "" {
		return fmt.Errorf("session file of %s not found", id)
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	r := bufio.NewReaderSize(in, 1<<20)
	owner, copyOwner := []byte(`"sessionId":"`+id+`"`), []byte(`"sessionId":"`+copyID+`"`) // paths in the text stay
	var kept bytes.Buffer
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			kept.Write(bytes.ReplaceAll(line, owner, copyOwner))
			var row struct {
				UUID string `json:"uuid"`
			}
			if json.Unmarshal(line, &row) == nil && row.UUID == atUUID {
				return os.WriteFile(filepath.Join(filepath.Dir(src), copyID+".jsonl"), kept.Bytes(), 0o600)
			}
		}
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("message %s is not in the session file", atUUID)
		}
		if err != nil {
			return err
		}
	}
}
