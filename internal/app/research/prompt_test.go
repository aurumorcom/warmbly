package research

import (
	"strings"
	"testing"
	"time"

	"github.com/warmbly/warmbly/internal/models"
)

func TestFormatSocial(t *testing.T) {
	if got := formatSocial(nil); len(got) != 0 {
		t.Fatalf("nil social = %+v, want empty", got)
	}
	if got := formatSocial(models.ContactSocial{}); len(got) != 0 {
		t.Fatalf("empty social = %+v, want empty", got)
	}

	now := time.Now()
	consent := models.ConsentOptIn
	social := models.ContactSocial{
		models.SocialFacebook:  {Handle: "janedoe.fb"},
		models.SocialInstagram: {Handle: "  jane.doe  "},
		models.SocialLinkedIn:  {Handle: "jane-doe", ConsentBasis: &consent, ConsentRecordedAt: &now},
		models.SocialWhatsApp:  {Handle: "   "},
		models.SocialTelegram:  {Handle: "@janedoe"},
	}

	got := formatSocial(social)
	want := []Social{
		{Label: "LinkedIn", Value: "https://www.linkedin.com/in/jane-doe"},
		{Label: "Instagram", Value: "jane.doe"},
		{Label: "Telegram", Value: "@janedoe"},
		{Label: "Facebook", Value: "janedoe.fb"},
	}
	if len(got) != len(want) {
		t.Fatalf("len(got) = %d, want %d (%+v)", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got[%d] = %+v, want %+v", i, got[i], want[i])
		}
		if strings.Contains(got[i].Value, models.ConsentOptIn) {
			t.Fatalf("consent metadata leaked into social entry: %+v", got[i])
		}
	}
}

func TestBuildSystemPromptIncludesSocial(t *testing.T) {
	withSocial := BuildSystemPrompt(PromptData{
		FirstName: "Jane",
		LastName:  "Doe",
		Social: []Social{
			{Label: "LinkedIn", Value: "https://www.linkedin.com/in/jane-doe"},
			{Label: "Instagram", Value: "jane.doe"},
		},
	})
	wantLine := "Social profiles: LinkedIn=https://www.linkedin.com/in/jane-doe; Instagram=jane.doe;"
	if !strings.Contains(withSocial, wantLine) {
		t.Fatalf("prompt missing %q in:\n%s", wantLine, withSocial)
	}

	withoutSocial := BuildSystemPrompt(PromptData{
		FirstName: "Jane",
		LastName:  "Doe",
	})
	if strings.Contains(withoutSocial, "Social profiles:") {
		t.Fatalf("prompt without social should omit Social profiles line:\n%s", withoutSocial)
	}
}
