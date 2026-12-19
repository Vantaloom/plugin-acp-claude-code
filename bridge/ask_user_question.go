package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"vantaloom.dev/sdk/go/acp"
)

// Claude's native `AskUserQuestion` reaches the bridge as a `can_use_tool` permission request (stream-json with
// `--permission-prompt-tool stdio`). Instead of an allow / reject card, the questions go to the client as an ACP
// `elicitation/create` form — the same question card Vantaloom's own `ask_user` uses — and the answers return to
// Claude the way its SDK expects: `allow` with `updatedInput.answers` (question text → chosen label(s), multi-select
// comma-separated, a typed answer as-is) and `annotations[question].unanswered` for skipped questions.

const askUserQuestionToolName = "AskUserQuestion"

// claudeNoPreference is the answer text Claude reads as "the user gave no answer" (see AskUserQuestionOutput).
const claudeNoPreference = "[No preference]"

type claudeQuestion struct {
	Question    string `json:"question"`
	Header      string `json:"header"`
	MultiSelect bool   `json:"multiSelect"`
	Options     []struct {
		Label       string `json:"label"`
		Description string `json:"description"`
	} `json:"options"`
}

type elicitedAnswer struct {
	ID       string   `json:"id"`
	Selected []string `json:"selected"`
	Custom   string   `json:"custom"`
}

// askUserQuestionElicitation turns AskUserQuestion's input into the form elicitation the client shows.
func askUserQuestionElicitation(sessionID string, input json.RawMessage) (acp.ElicitationCreateParams, []claudeQuestion, error) {
	var in struct {
		Questions []claudeQuestion `json:"questions"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return acp.ElicitationCreateParams{}, nil, fmt.Errorf("AskUserQuestion input: %w", err)
	}
	if len(in.Questions) == 0 {
		return acp.ElicitationCreateParams{}, nil, fmt.Errorf("AskUserQuestion input has no questions")
	}
	type option struct {
		Label       string `json:"label"`
		Description string `json:"description,omitempty"`
	}
	type question struct {
		ID          string   `json:"id"`
		Question    string   `json:"question"`
		Header      string   `json:"header,omitempty"`
		MultiSelect bool     `json:"multiSelect,omitempty"`
		Options     []option `json:"options,omitempty"`
		AllowCustom bool     `json:"allowCustom"`
	}
	questions := make([]question, 0, len(in.Questions))
	props := map[string]any{}
	for i, q := range in.Questions {
		text := strings.TrimSpace(q.Question)
		if text == "" {
			return acp.ElicitationCreateParams{}, nil, fmt.Errorf("AskUserQuestion question %d is empty", i+1)
		}
		id := fmt.Sprintf("q%d", i+1)
		// Claude always offers a free-text answer next to the options.
		out := question{ID: id, Question: text, Header: strings.TrimSpace(q.Header), MultiSelect: q.MultiSelect, AllowCustom: true}
		var labels []string
		for _, o := range q.Options {
			if l := strings.TrimSpace(o.Label); l != "" {
				out.Options = append(out.Options, option{Label: l, Description: strings.TrimSpace(o.Description)})
				labels = append(labels, l)
			}
		}
		questions = append(questions, out)
		if q.MultiSelect && len(labels) > 0 {
			props[id] = map[string]any{"type": "array", "title": text, "items": map[string]any{"type": "string", "enum": labels}}
		} else {
			props[id] = map[string]any{"type": "string", "title": text}
		}
	}
	schema, _ := json.Marshal(map[string]any{"type": "object", "properties": props})
	message := questions[0].Question
	if len(questions) > 1 {
		message = fmt.Sprintf("%d questions", len(questions))
	}
	return acp.ElicitationCreateParams{
		SessionID:       sessionID,
		Mode:            "form",
		Message:         message,
		RequestedSchema: schema,
		Meta:            map[string]any{"vantaloom/questions": questions},
	}, in.Questions, nil
}

// askUserQuestionResponse builds the `can_use_tool` reply for the user's reaction to the question card.
func askUserQuestionResponse(input json.RawMessage, questions []claudeQuestion, res acp.ElicitationCreateResult) map[string]any {
	if res.Action != "accept" && res.Action != "decline" {
		return map[string]any{"behavior": "deny", "message": "The user dismissed the question without answering."}
	}
	byID := map[string]elicitedAnswer{}
	if res.Action == "accept" {
		var content struct {
			Answers []elicitedAnswer `json:"answers"`
		}
		_ = json.Unmarshal(res.Content, &content)
		for _, a := range content.Answers {
			byID[a.ID] = a
		}
	}
	answers := map[string]string{}
	annotations := map[string]any{}
	for i, q := range questions {
		key := strings.TrimSpace(q.Question)
		a := byID[fmt.Sprintf("q%d", i+1)]
		parts := make([]string, 0, len(a.Selected)+1)
		for _, s := range a.Selected {
			if s = strings.TrimSpace(s); s != "" {
				parts = append(parts, s)
			}
		}
		if c := strings.TrimSpace(a.Custom); c != "" {
			parts = append(parts, c)
		}
		if len(parts) == 0 {
			answers[key] = claudeNoPreference
			annotations[key] = map[string]any{"unanswered": "skipped"}
			continue
		}
		answers[key] = strings.Join(parts, ", ")
	}
	updated := map[string]any{}
	_ = json.Unmarshal(input, &updated)
	updated["answers"] = answers
	if len(annotations) > 0 {
		updated["annotations"] = annotations
	}
	return map[string]any{"behavior": "allow", "updatedInput": updated}
}

// answerAskUserQuestion asks the client and returns the `can_use_tool` response body.
func (b *Bridge) answerAskUserQuestion(ctx context.Context, sessionID string, input json.RawMessage) map[string]any {
	if !b.clientForms.Load() {
		return map[string]any{"behavior": "deny", "message": "This client cannot show questions to the user; continue without asking."}
	}
	params, questions, err := askUserQuestionElicitation(sessionID, input)
	if err != nil {
		return map[string]any{"behavior": "deny", "message": err.Error()}
	}
	var res acp.ElicitationCreateResult
	if err := b.acpPeer.Call(ctx, acp.MethodElicitationCreate, params, &res); err != nil {
		return map[string]any{"behavior": "deny", "message": "Could not ask the user: " + err.Error()}
	}
	return askUserQuestionResponse(input, questions, res)
}
