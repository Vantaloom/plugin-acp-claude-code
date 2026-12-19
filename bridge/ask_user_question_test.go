package bridge

import (
	"encoding/json"
	"testing"

	"vantaloom.dev/sdk/go/acp"
)

const sampleAskInput = `{"questions":[
 {"question":"Which color?","header":"Color","multiSelect":false,"options":[{"label":"Red","description":"warm"},{"label":"Blue","description":"cool"}]},
 {"question":"Which sizes?","header":"Size","multiSelect":true,"options":[{"label":"S","description":""},{"label":"M","description":""},{"label":"L","description":""}]},
 {"question":"Anything else?","header":"Notes","multiSelect":false,"options":[{"label":"No","description":""},{"label":"Yes","description":""}]}
],"metadata":{"source":"test"}}`

func TestAskUserQuestionElicitationCarriesQuestions(t *testing.T) {
	params, questions, err := askUserQuestionElicitation("sess-1", json.RawMessage(sampleAskInput))
	if err != nil {
		t.Fatal(err)
	}
	if params.SessionID != "sess-1" || params.Mode != "form" || params.Message != "3 questions" {
		t.Fatalf("params = %+v", params)
	}
	if len(questions) != 3 {
		t.Fatalf("questions = %d", len(questions))
	}
	b, _ := json.Marshal(params.Meta["vantaloom/questions"])
	var qs []struct {
		ID          string `json:"id"`
		MultiSelect bool   `json:"multiSelect"`
		AllowCustom bool   `json:"allowCustom"`
		Options     []struct {
			Label string `json:"label"`
		} `json:"options"`
	}
	if err := json.Unmarshal(b, &qs); err != nil {
		t.Fatal(err)
	}
	if len(qs) != 3 || qs[0].ID != "q1" || !qs[1].MultiSelect || !qs[0].AllowCustom || len(qs[1].Options) != 3 {
		t.Fatalf("meta questions = %s", b)
	}
}

func TestAskUserQuestionResponseMapsAnswers(t *testing.T) {
	_, questions, err := askUserQuestionElicitation("s", json.RawMessage(sampleAskInput))
	if err != nil {
		t.Fatal(err)
	}
	content := `{"answers":[{"id":"q1","selected":["Blue"]},{"id":"q2","selected":["S","L"],"custom":"XL"},{"id":"q3","selected":[]}]}`
	resp := askUserQuestionResponse(json.RawMessage(sampleAskInput), questions, acp.ElicitationCreateResult{Action: "accept", Content: json.RawMessage(content)})
	if resp["behavior"] != "allow" {
		t.Fatalf("resp = %+v", resp)
	}
	updated := resp["updatedInput"].(map[string]any)
	answers := updated["answers"].(map[string]string)
	if answers["Which color?"] != "Blue" || answers["Which sizes?"] != "S, L, XL" || answers["Anything else?"] != claudeNoPreference {
		t.Fatalf("answers = %+v", answers)
	}
	ann := updated["annotations"].(map[string]any)
	if _, ok := ann["Anything else?"]; !ok || len(ann) != 1 {
		t.Fatalf("annotations = %+v", ann)
	}
	if _, ok := updated["questions"]; !ok {
		t.Fatal("updatedInput must keep the original questions")
	}
	if _, ok := updated["metadata"]; !ok {
		t.Fatal("updatedInput must keep the other original fields")
	}
}

func TestAskUserQuestionResponseSkipAndDismiss(t *testing.T) {
	_, questions, _ := askUserQuestionElicitation("s", json.RawMessage(sampleAskInput))
	skipped := askUserQuestionResponse(json.RawMessage(sampleAskInput), questions, acp.ElicitationCreateResult{Action: "decline"})
	if skipped["behavior"] != "allow" {
		t.Fatalf("skip = %+v", skipped)
	}
	answers := skipped["updatedInput"].(map[string]any)["answers"].(map[string]string)
	for q, a := range answers {
		if a != claudeNoPreference {
			t.Fatalf("skip answer for %q = %q", q, a)
		}
	}
	dismissed := askUserQuestionResponse(json.RawMessage(sampleAskInput), questions, acp.ElicitationCreateResult{Action: "cancel"})
	if dismissed["behavior"] != "deny" {
		t.Fatalf("dismiss = %+v", dismissed)
	}
}

func TestAskUserQuestionElicitationRejectsEmpty(t *testing.T) {
	if _, _, err := askUserQuestionElicitation("s", json.RawMessage(`{"questions":[]}`)); err == nil {
		t.Fatal("expected error for no questions")
	}
	if _, _, err := askUserQuestionElicitation("s", json.RawMessage(`{"questions":[{"question":"  "}]}`)); err == nil {
		t.Fatal("expected error for blank question")
	}
}
