package transcript

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
)

// ImportClaudeTranscript reads a Claude Code session into canonical rounds, the way the CLI replays it: every prompt
// the person sent starts a round; thinking, tool calls (with their results and how long they took) and replies follow;
// background task notifications and `!` shell commands are notices inside the round. Lines that were never part of
// the conversation (sub-agent side chains, skill text, compaction summaries, local command echoes, API error stand-ins,
// synthetic replies) are left out; a line that is not JSON (a write cut short) is skipped. The file is only read.
func ImportClaudeTranscript(srcPath string) (title, cwd string, rounds []*acphostv1.CanonicalRound, err error) {
	title, cwd, rounds, _, err = ImportClaudeTranscriptTail(srcPath, 0)
	return title, cwd, rounds, err
}

// ImportClaudeTranscriptTail reads a Claude Code session like ImportClaudeTranscript; when lastNRounds > 0, only the
// trailing lastNRounds rounds are retained in memory while totalRounds counts all rounds and title / cwd still reflect
// the whole session. Duplicate blocks emitted under the same assistant message.id are deduplicated idempotently.
func ImportClaudeTranscriptTail(srcPath string, lastNRounds int) (title, cwd string, rounds []*acphostv1.CanonicalRound, totalRounds uint32, err error) {
	if lastNRounds < 0 {
		return "", "", nil, 0, errors.New("last_n_rounds must not be negative")
	}
	f, err := os.Open(srcPath)
	if err != nil {
		return "", "", nil, 0, err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), maxLineBytes)

	type openToolEntry struct {
		round *acphostv1.CanonicalRound
		item  *acphostv1.CanonicalTurnItem
	}

	var (
		t             titles
		firstPrompt   promptTitle
		cur           *acphostv1.CanonicalRound
		openTools     = map[string]openToolEntry{}
		seenMsgBlocks = map[string]bool{}
	)
	startRound := func(at int64) {
		clear(seenMsgBlocks)
		totalRounds++
		cur = &acphostv1.CanonicalRound{
			RoundId:         fmt.Sprintf("claude-r-%d", totalRounds),
			StartedAtUnixMs: at,
			EndedAtUnixMs:   at,
			SourceRuntimeId: "claude-code",
		}
		rounds = append(rounds, cur)
		if lastNRounds > 0 && len(rounds) > lastNRounds {
			evicted := rounds[0]
			for id, ent := range openTools {
				if ent.round == evicted {
					delete(openTools, id)
				}
			}
			rounds[0] = nil
			rounds = rounds[1:]
			if cap(rounds) > 2*lastNRounds+16 {
				rounds = slices.Clone(rounds)
			}
		}
	}
	add := func(it *acphostv1.CanonicalTurnItem) {
		if cur == nil {
			startRound(it.GetAtUnixMs())
		}
		cur.Items = append(cur.Items, it)
		if it.GetAtUnixMs() > cur.EndedAtUnixMs {
			cur.EndedAtUnixMs = it.GetAtUnixMs()
		}
	}
	takeMsgBlock := func(msgID, kind, key string) bool {
		if msgID == "" {
			return true
		}
		k := msgID + "\x00" + kind + "\x00" + key
		if seenMsgBlocks[k] {
			return false
		}
		seenMsgBlocks[k] = true
		return true
	}

	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || !wanted(line) {
			continue
		}
		var r row
		if json.Unmarshal(line, &r) != nil || t.take(&r) {
			continue
		}
		if r.Type != "user" && r.Type != "assistant" {
			continue
		}
		if cwd == "" && strings.TrimSpace(r.Cwd) != "" && !r.IsSidechain {
			cwd = strings.TrimSpace(r.Cwd)
		}
		if r.skipped() {
			continue
		}
		at := r.at()
		switch r.Type {
		case "user":
			kind, text, label, results := classifyUser(&r)
			switch kind {
			case userToolResult:
				for _, tr := range results {
					ent, ok := openTools[tr.id]
					if !ok {
						continue
					}
					tc := ent.item
					tc.OutputText, tc.IsError = tr.output, tr.isErr
					if at > 0 && tc.GetAtUnixMs() > 0 && at >= tc.GetAtUnixMs() {
						tc.DurationMs = uint64(at - tc.GetAtUnixMs())
					}
					if cur != nil && at > cur.EndedAtUnixMs {
						cur.EndedAtUnixMs = at
					}
					delete(openTools, tr.id)
				}
			case userPrompt:
				firstPrompt.offer(text)
				startRound(at)
				add(&acphostv1.CanonicalTurnItem{Kind: "user", Text: text, AtUnixMs: at})
			case userNotice:
				add(&acphostv1.CanonicalTurnItem{Kind: "notice", Text: text, Label: label, AtUnixMs: at})
			}

		case "assistant":
			if r.Message.Model == "<synthetic>" {
				continue
			}
			var blocks []struct {
				Type     string          `json:"type"`
				Text     string          `json:"text"`
				Thinking string          `json:"thinking"`
				ID       string          `json:"id"`
				Name     string          `json:"name"`
				Input    json.RawMessage `json:"input"`
			}
			if json.Unmarshal(r.Message.Content, &blocks) != nil {
				continue
			}
			msgID := strings.TrimSpace(r.Message.ID)
			for _, blk := range blocks {
				switch blk.Type {
				case "thinking":
					if strings.TrimSpace(blk.Thinking) != "" && takeMsgBlock(msgID, "thinking", blk.Thinking) {
						add(&acphostv1.CanonicalTurnItem{Kind: "thought", Text: blk.Thinking, AtUnixMs: at})
					}
				case "text":
					if strings.TrimSpace(blk.Text) != "" && takeMsgBlock(msgID, "text", blk.Text) {
						add(&acphostv1.CanonicalTurnItem{Kind: "assistant", Text: blk.Text, AtUnixMs: at})
					}
				case "tool_use":
					args := strings.TrimSpace(string(blk.Input))
					if args == "" || args == "null" {
						args = "{}"
					}
					dedupKey := blk.ID
					if dedupKey == "" {
						dedupKey = blk.Name + "\x00" + args
					}
					if !takeMsgBlock(msgID, "tool_use", dedupKey) {
						continue
					}
					item := &acphostv1.CanonicalTurnItem{Kind: "tool", CallId: blk.ID, ToolName: blk.Name, ArgumentsJson: args, AtUnixMs: at}
					add(item)
					if blk.ID != "" {
						openTools[blk.ID] = openToolEntry{round: cur, item: item}
					}
				}
			}
			if cur != nil && cur.SourceModelId == "" && r.Message.Model != "" {
				cur.SourceModelId = r.Message.Model
			}
		}
	}
	if err := sc.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return "", "", nil, 0, fmt.Errorf("%s has a line longer than %d MB", srcPath, maxLineBytes>>20)
		}
		return "", "", nil, 0, fmt.Errorf("read %s: %w", srcPath, err)
	}
	if totalRounds == 0 || len(rounds) == 0 {
		return "", "", nil, 0, fmt.Errorf("%s has no messages to import", srcPath)
	}
	title = t.best()
	if title == "" {
		title = adapterkit.ShortTitle(firstPrompt.best(), 80)
	}
	return title, cwd, rounds, totalRounds, nil
}
