package personal

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPersonalSyncObjectTypeAllowlist(t *testing.T) {
	want := []string{
		ObjectTypeProfile,
		ObjectTypeMemory,
		ObjectTypeRuleCandidate,
		ObjectTypeSkillCandidate,
		ObjectTypeSoul,
		ObjectTypeDiary,
		ObjectTypeGoal,
		ObjectTypeSchedule,
		ObjectTypeFeedPost,
		ObjectTypeFeedPreferences,
		ObjectTypeIdeaMark,
		ObjectTypeLibraryItem,
		ObjectTypeSkillSetting,
		ObjectTypeConnectorSetting,
	}
	got := PersonalSyncObjectTypes()
	if len(got) != len(want) {
		t.Fatalf("PersonalSyncObjectTypes() has %d entries, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("PersonalSyncObjectTypes()[%d] = %q, want %q", i, got[i], want[i])
		}
		if !IsPersonalSyncObjectType(got[i]) {
			t.Errorf("allowlisted type %q was not recognized", got[i])
		}
	}
	got[0] = "mutated"
	if PersonalSyncObjectTypes()[0] != ObjectTypeProfile {
		t.Fatal("PersonalSyncObjectTypes returned shared mutable storage")
	}
	if IsPersonalSyncObjectType("profile_extra") || IsPersonalSyncObjectType("Profile") {
		t.Fatal("unallowlisted type was recognized")
	}
}

func TestValidateObjectIdentifier(t *testing.T) {
	valid := []struct{ objectType, objectID string }{
		{ObjectTypeProfile, ProfileObjectID},
		{ObjectTypeMemory, "global"},
		{ObjectTypeMemory, "user"},
		{ObjectTypeMemory, "m_0123abcd"},
		{ObjectTypeRuleCandidate, "r_0123abcd"},
		{ObjectTypeSkillCandidate, "sk_0123abcd"},
		{ObjectTypeSoul, "soul_v1"},
		{ObjectTypeDiary, "2026-11-02"},
		{ObjectTypeGoal, "g_1234"},
		{ObjectTypeSchedule, "j1234567"},
		{ObjectTypeFeedPost, "feedpost_2026-11-02-01"},
		{ObjectTypeFeedPreferences, "default"},
		{ObjectTypeIdeaMark, "train-watch"},
		{ObjectTypeLibraryItem, "library-item_1"},
		{ObjectTypeSkillSetting, "builtin_weather"},
		{ObjectTypeSkillSetting, "builtin_ideas"},
		{ObjectTypeConnectorSetting, "catalogue_calendar"},
	}
	for _, test := range valid {
		t.Run(test.objectType+"/"+test.objectID, func(t *testing.T) {
			if err := ValidateObjectIdentifier(test.objectType, test.objectID); err != nil {
				t.Fatalf("valid identifier rejected: %v", err)
			}
		})
	}

	invalid := []struct{ objectType, objectID string }{
		{"unknown", "ok"},
		{"memory", "other"},
		{"memory", "m_0123ABCd"},
		{"memory", "m_0123abc"},
		{"skill_candidate", "sk_0123ABCd"},
		{"skill_candidate", "../skill"},
		{"profile", "other"},
		{"feed_preferences", "default2"},
		{"skill_setting", "weather"},
		{"skill_setting", "builtin_"},
		{"connector_setting", "calendar"},
		{"connector_setting", "catalogue_"},
		{"schedule", "s1234567"},
		{"diary", ".."},
		{"diary", "bad/id"},
		{"diary", "bad\\id"},
		{"diary", strings.Repeat("a", 129)},
	}
	for _, test := range invalid {
		t.Run(test.objectType+"/"+test.objectID, func(t *testing.T) {
			if err := ValidateObjectIdentifier(test.objectType, test.objectID); err == nil {
				t.Fatal("invalid identifier accepted")
			}
		})
	}
}

func TestValidateObjectBodyAcceptsAllowlistedShapesAndBoundaries(t *testing.T) {
	valid := []struct {
		objectType string
		objectID   string
		body       string
	}{
		{ObjectTypeMemory, "m_0123abcd", `{"content":"x","category":"` + strings.Repeat("c", 64) + `"}`},
		{ObjectTypeSoul, "agent_soul", `{"name":"` + strings.Repeat("n", 80) + `","emoji":"` + strings.Repeat("e", 16) + `","style":"` + strings.Repeat("s", 64) + `","lang":"en_US-123456789","content":"x"}`},
		{ObjectTypeDiary, "2026-11-02", `{"date":"2024-02-29","content":"x"}`},
		{ObjectTypeGoal, "g_1234", `{"title":"Learn Go","description":"Practice every week.","status":"active","steps":[{"id":"s_1","title":"Read the tour","status":"in_progress"}],"related_material_ids":["library_1"]}`},
		{ObjectTypeSchedule, "j1234567", `{"status":"enabled","host_id":"h1234567","model_id":"morde-default","title":"Morning report","objective":"Check a local report","timing":{"kind":"daily","starts_on":"2026-11-02","local_time":"09:00","time_zone":"Asia/Shanghai"},"budget":{"active_seconds":60,"tool_calls":2,"model_tokens":100},"misfire_policy":"skip","notification_events":["completed"]}`},
		{ObjectTypeFeedPost, "2026-11-02-01", `{"title":"` + strings.Repeat("t", 200) + `","type":"` + strings.Repeat("y", 32) + `","emoji":"` + strings.Repeat("e", 16) + `","created_at":"2026-11-02T12:30:45.123Z","liked":false,"body":"x"}`},
		{ObjectTypeFeedPreferences, "default", `{"content":"` + strings.Repeat("p", 8192) + `"}`},
		{ObjectTypeIdeaMark, "train-watch", `{"state":"saved"}`},
		{ObjectTypeIdeaMark, "train-watch", `{"state":"dismissed"}`},
		{ObjectTypeLibraryItem, "item_1", `{"name":"` + strings.Repeat("n", 255) + `","kind":"media","mime":"` + strings.Repeat("m", 128) + `","size_bytes":0}`},
		{ObjectTypeLibraryItem, "item_2", `{"name":"x","kind":"artifact","attachment_id":"pa_0123456789abcdef0123456789abcdef","mime":"application/pdf","size_bytes":20}`},
		{ObjectTypeSkillSetting, "builtin_weather", `{"enabled":false}`},
		{ObjectTypeSkillSetting, "builtin_ideas", `{"enabled":false}`},
		{ObjectTypeSkillCandidate, "sk_0123abcd", `{"scope":"personal","status":"candidate","name":"Weekly review","description":"Review goals and plans","content":"Read goals, list blockers, and draft next steps."}`},
		{ObjectTypeSkillCandidate, "sk_abcdef01", `{"scope":"personal","status":"validated","name":"Weekly review","description":"Review goals and plans","content":"Read goals, list blockers, and draft next steps."}`},
		{ObjectTypeSkillCandidate, "sk_abcdef02", `{"scope":"personal","status":"active","name":"Weekly review","description":"Review goals and plans","content":"Read goals, list blockers, and draft next steps."}`},
		{ObjectTypeSkillCandidate, "sk_abcdef03", `{"scope":"personal","status":"candidate","name":"Task method","description":"Review the verified method","content":"Compare the event dates.","source":{"kind":"task_validation_result","task_id":"q1234567","conversation_id":"c1234567","task_revision":0,"result_sequence":12,"result_sha256":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","message_id":"m1234567","claim_id":"claim-1","shadow_version":1}}`},
		{ObjectTypeConnectorSetting, "catalogue_calendar", `{"auth":"open","enabled":true}`},
	}
	for _, test := range valid {
		t.Run(test.objectType, func(t *testing.T) {
			if err := ValidateObjectBody(test.objectType, test.objectID, []byte(test.body)); err != nil {
				t.Fatalf("valid body rejected: %v", err)
			}
		})
	}

	if err := ValidateObjectBody(ObjectTypeMemory, "global", []byte(`{"content":"`+strings.Repeat("你", 65536)+`"}`)); err != nil {
		t.Fatalf("maximum rune length rejected: %v", err)
	}
	if err := ValidateObjectBody(ObjectTypeProfile, ProfileObjectID, []byte(`{"name":"Muse","avatar":"dragon"}`)); err != nil {
		t.Fatalf("valid profile body rejected: %v", err)
	}
}

func TestSkillCandidateSourceRequiresBoundedIdentity(t *testing.T) {
	valid := SkillCandidateSource{Kind: SkillCandidateSourceTaskValidationResult, TaskID: "q1234567",
		ConversationID: "c1234567", TaskRevision: 0, ResultSequence: 1,
		ResultSHA256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		MessageID:    "m1234567", ClaimID: "claim-1", ShadowVersion: 1}
	if !ValidSkillCandidateSource(valid) {
		t.Fatal("revision zero source identity should be valid")
	}
	for name, mutate := range map[string]func(*SkillCandidateSource){
		"kind":              func(value *SkillCandidateSource) { value.Kind = "free_form" },
		"task":              func(value *SkillCandidateSource) { value.TaskID = "../../task" },
		"conversation":      func(value *SkillCandidateSource) { value.ConversationID = "c" },
		"negative revision": func(value *SkillCandidateSource) { value.TaskRevision = -1 },
		"sequence":          func(value *SkillCandidateSource) { value.ResultSequence = 0 },
		"digest":            func(value *SkillCandidateSource) { value.ResultSHA256 = strings.Repeat("A", 64) },
		"message":           func(value *SkillCandidateSource) { value.MessageID = "m" },
		"claim":             func(value *SkillCandidateSource) { value.ClaimID = "claim\nforged" },
		"shadow version":    func(value *SkillCandidateSource) { value.ShadowVersion = 2 },
	} {
		t.Run(name, func(t *testing.T) {
			value := valid
			mutate(&value)
			if ValidSkillCandidateSource(value) {
				t.Fatalf("invalid source accepted: %+v", value)
			}
		})
	}
	encoded, err := json.Marshal(SkillCandidateBody{Scope: "personal", Status: SkillCandidatePending,
		Name: "Task method", Description: "Review the verified method", Content: "Compare the event dates.", Source: &valid})
	if err != nil || ValidateObjectBody(ObjectTypeSkillCandidate, "sk_abcdef04", encoded) != nil {
		t.Fatalf("valid source-bound candidate rejected: %s err=%v", encoded, err)
	}
}

func TestValidateObjectBodyRejectsUnknownFieldsAndMalformedJSON(t *testing.T) {
	invalid := []struct {
		name       string
		objectType string
		objectID   string
		body       string
	}{
		{"not object", ObjectTypeMemory, "global", `[]`},
		{"null", ObjectTypeMemory, "global", `null`},
		{"trailing JSON", ObjectTypeMemory, "global", `{"content":"x"}{}`},
		{"trailing garbage", ObjectTypeMemory, "global", `{"content":"x"} garbage`},
		{"missing required", ObjectTypeMemory, "global", `{}`},
		{"empty required", ObjectTypeMemory, "global", `{"content":""}`},
		{"null optional", ObjectTypeMemory, "global", `{"content":"x","category":null}`},
		{"case changed field", ObjectTypeMemory, "global", `{"Content":"x"}`},
		{"unknown field", ObjectTypeMemory, "global", `{"content":"x","owner_id":"u123"}`},
		{"SOUL icon data URI denied", ObjectTypeSoul, "soul", `{"name":"Muse","content":"x","icon":"data:image/png;base64,secret"}`},
		{"invalid lang", ObjectTypeSoul, "soul", `{"name":"Muse","lang":"en/US","content":"x"}`},
		{"invalid diary date", ObjectTypeDiary, "2026-11-02", `{"date":"2025-02-29","content":"x"}`},
		{"goal unknown field denied", ObjectTypeGoal, "g_1", `{"title":"Learn Go","status":"active","steps":[],"owner_id":"u1234567"}`},
		{"goal status invalid", ObjectTypeGoal, "g_1", `{"title":"Learn Go","status":"running","steps":[]}`},
		{"goal step status invalid", ObjectTypeGoal, "g_1", `{"title":"Learn Go","status":"active","steps":[{"id":"s_1","title":"Read","status":"running"}]}`},
		{"goal duplicate step IDs denied", ObjectTypeGoal, "g_1", `{"title":"Learn Go","status":"active","steps":[{"id":"s_1","title":"Read","status":"pending"},{"id":"s_1","title":"Practice","status":"pending"}]}`},
		{"goal duplicate material IDs denied", ObjectTypeGoal, "g_1", `{"title":"Learn Go","status":"active","steps":[],"related_material_ids":["library_1","library_1"]}`},
		{"goal path field denied", ObjectTypeGoal, "g_1", `{"title":"Learn Go","status":"active","steps":[],"path":"/private/file"}`},
		{"schedule credentials denied", ObjectTypeSchedule, "j1234567", `{"status":"disabled","host_id":"h1234567","model_id":"morde-default","title":"Morning report","objective":"Check a local report","timing":{"kind":"daily","starts_on":"2026-11-02","local_time":"09:00","time_zone":"Asia/Shanghai"},"budget":{"active_seconds":60,"tool_calls":2,"model_tokens":100},"misfire_policy":"skip","notification_events":[],"auth_token_id":"t1234567"}`},
		{"schedule empty file intent denied", ObjectTypeSchedule, "j1234567", `{"status":"disabled","host_id":"h1234567","model_id":"morde-default","title":"Morning report","objective":"Check a local report","file_delivery_intent":"","timing":{"kind":"daily","starts_on":"2026-11-02","local_time":"09:00","time_zone":"Asia/Shanghai"},"budget":{"active_seconds":60,"tool_calls":2,"model_tokens":100},"misfire_policy":"skip","notification_events":[]}`},
		{"schedule required file intent denied", ObjectTypeSchedule, "j1234567", `{"status":"disabled","host_id":"h1234567","model_id":"morde-default","title":"Morning report","objective":"Check a local report","file_delivery_intent":"required","timing":{"kind":"daily","starts_on":"2026-11-02","local_time":"09:00","time_zone":"Asia/Shanghai"},"budget":{"active_seconds":60,"tool_calls":2,"model_tokens":100},"misfire_policy":"skip","notification_events":[]}`},
		{"feed source denied", ObjectTypeFeedPost, "post_1", `{"title":"t","type":"note","body":"b","source":["GLOBAL.md"]}`},
		{"invalid RFC3339", ObjectTypeFeedPost, "post_1", `{"title":"t","type":"note","body":"b","created_at":"2026-11-02"}`},
		{"idea session denied", ObjectTypeIdeaMark, "idea_1", `{"state":"saved","session_id":"chat"}`},
		{"idea state invalid", ObjectTypeIdeaMark, "idea_1", `{"state":"opened"}`},
		{"library path denied", ObjectTypeLibraryItem, "file_1", `{"name":"x","kind":"artifact","path":"attachments/a"}`},
		{"library slash denied", ObjectTypeLibraryItem, "file_1", `{"name":"a/b","kind":"artifact"}`},
		{"library backslash denied", ObjectTypeLibraryItem, "file_1", `{"name":"a\\b","kind":"artifact"}`},
		{"library dot name denied", ObjectTypeLibraryItem, "file_1", `{"name":"..","kind":"artifact"}`},
		{"invalid library attachment id denied", ObjectTypeLibraryItem, "file_1", `{"name":"x","kind":"artifact","attachment_id":"a"}`},
		{"negative library size denied", ObjectTypeLibraryItem, "file_1", `{"name":"x","kind":"artifact","size_bytes":-1}`},
		{"skill field denied", ObjectTypeSkillSetting, "builtin_weather", `{"enabled":true,"config":{"url":"https://example.invalid"}}`},
		{"personal skill permission field denied", ObjectTypeSkillCandidate, "sk_0123abcd", `{"scope":"personal","status":"candidate","name":"Workflow","description":"Description","content":"Instructions","permissions":["filesystem"]}`},
		{"personal skill external runtime field denied", ObjectTypeSkillCandidate, "sk_0123abcd", `{"scope":"personal","status":"candidate","name":"Workflow","description":"Description","content":"Instructions","runtime":"dsh"}`},
		{"connector URL denied", ObjectTypeConnectorSetting, "catalogue_calendar", `{"auth":"oauth","enabled":true,"url":"https://example.invalid"}`},
		{"connector grant denied", ObjectTypeConnectorSetting, "catalogue_calendar", `{"auth":"key","enabled":true,"grant":"secret"}`},
		{"SOUL absent in profile", ObjectTypeProfile, ProfileObjectID, `{"name":"Muse","avatar":"face"}`},
		{"profile trailing JSON", ObjectTypeProfile, ProfileObjectID, `{"name":"Muse","avatar":"dragon"}{}`},
	}
	for _, test := range invalid {
		t.Run(test.name, func(t *testing.T) {
			if err := ValidateObjectBody(test.objectType, test.objectID, []byte(test.body)); err == nil {
				t.Fatal("invalid body accepted")
			}
		})
	}

	if err := ValidateObjectBody(ObjectTypeMemory, "global", []byte(`{"content":"x"}`+strings.Repeat(" ", MaxMutationBodyBytes))); err == nil {
		t.Fatal("body larger than MaxMutationBodyBytes accepted")
	}
	if err := ValidateObjectBody(ObjectTypeMemory, "not-global", []byte(`{"content":"x"}`)); err == nil {
		t.Fatal("body with an invalid object ID accepted")
	}
}

func TestValidateObjectBodyRejectsFieldLimitAndEnumViolations(t *testing.T) {
	invalid := []struct {
		name       string
		objectType string
		objectID   string
		body       string
	}{
		{"memory content too long", ObjectTypeMemory, "global", `{"content":"` + strings.Repeat("x", 65537) + `"}`},
		{"memory category too long", ObjectTypeMemory, "global", `{"content":"x","category":"` + strings.Repeat("c", 65) + `"}`},
		{"soul name too long", ObjectTypeSoul, "soul", `{"name":"` + strings.Repeat("n", 81) + `","content":"x"}`},
		{"soul emoji too long", ObjectTypeSoul, "soul", `{"name":"Muse","emoji":"` + strings.Repeat("e", 17) + `","content":"x"}`},
		{"soul style too long", ObjectTypeSoul, "soul", `{"name":"Muse","style":"` + strings.Repeat("s", 65) + `","content":"x"}`},
		{"soul lang too long", ObjectTypeSoul, "soul", `{"name":"Muse","lang":"` + strings.Repeat("e", 17) + `","content":"x"}`},
		{"diary content too long", ObjectTypeDiary, "diary_1", `{"date":"2026-11-02","content":"` + strings.Repeat("x", 65537) + `"}`},
		{"feed title too long", ObjectTypeFeedPost, "post_1", `{"title":"` + strings.Repeat("t", 201) + `","type":"note","body":"b"}`},
		{"feed type too long", ObjectTypeFeedPost, "post_1", `{"title":"t","type":"` + strings.Repeat("y", 33) + `","body":"b"}`},
		{"feed emoji too long", ObjectTypeFeedPost, "post_1", `{"title":"t","type":"note","emoji":"` + strings.Repeat("e", 17) + `","body":"b"}`},
		{"feed body too long", ObjectTypeFeedPost, "post_1", `{"title":"t","type":"note","body":"` + strings.Repeat("b", 65537) + `"}`},
		{"feed preferences too long", ObjectTypeFeedPreferences, "default", `{"content":"` + strings.Repeat("p", 8193) + `"}`},
		{"library name too long", ObjectTypeLibraryItem, "file_1", `{"name":"` + strings.Repeat("n", 256) + `","kind":"artifact"}`},
		{"library mime too long", ObjectTypeLibraryItem, "file_1", `{"name":"x","kind":"artifact","mime":"` + strings.Repeat("m", 129) + `"}`},
		{"personal skill name too long", ObjectTypeSkillCandidate, "sk_0123abcd", `{"scope":"personal","status":"candidate","name":"` + strings.Repeat("n", 81) + `","description":"x","content":"y"}`},
		{"personal skill description too long", ObjectTypeSkillCandidate, "sk_0123abcd", `{"scope":"personal","status":"candidate","name":"x","description":"` + strings.Repeat("d", 241) + `","content":"y"}`},
		{"personal skill content too long", ObjectTypeSkillCandidate, "sk_0123abcd", `{"scope":"personal","status":"candidate","name":"x","description":"y","content":"` + strings.Repeat("c", MaxSkillCandidateContentRunes+1) + `"}`},
		{"library kind invalid", ObjectTypeLibraryItem, "file_1", `{"name":"x","kind":"attachment"}`},
		{"library dot name denied", ObjectTypeLibraryItem, "file_1", `{"name":".","kind":"artifact"}`},
		{"library control denied", ObjectTypeLibraryItem, "file_1", "{\"name\":\"a\\u0001b\",\"kind\":\"artifact\"}"},
		{"skill enabled type invalid", ObjectTypeSkillSetting, "builtin_weather", `{"enabled":"true"}`},
		{"connector auth invalid", ObjectTypeConnectorSetting, "catalogue_calendar", `{"auth":"bearer","enabled":true}`},
		{"connector enabled type invalid", ObjectTypeConnectorSetting, "catalogue_calendar", `{"auth":"key","enabled":1}`},
		{"goal title too long", ObjectTypeGoal, "g_1", `{"title":"` + strings.Repeat("g", 201) + `","status":"active","steps":[]}`},
		{"goal step note too long", ObjectTypeGoal, "g_1", `{"title":"Learn Go","status":"active","steps":[{"id":"s_1","title":"Read","status":"done","note":"` + strings.Repeat("n", 2001) + `"}]}`},
	}
	for _, test := range invalid {
		t.Run(test.name, func(t *testing.T) {
			if err := ValidateObjectBody(test.objectType, test.objectID, []byte(test.body)); err == nil {
				t.Fatal("invalid body accepted")
			}
		})
	}
}

func TestValidatePersonalSkillCandidateBodyScopeStatusAndBounds(t *testing.T) {
	valid := []string{
		`{"scope":"personal","status":"candidate","name":"Weekly review","description":"Review goals and plans","content":"Read goals and list blockers."}`,
		`{"scope":"personal","status":"validated","name":"Weekly review","description":"Review goals and plans","content":"Read goals and list blockers."}`,
		`{"scope":"personal","status":"active","name":"Weekly review","description":"Review goals and plans","content":"Read goals and list blockers."}`,
	}
	for _, body := range valid {
		if err := ValidateObjectBody(ObjectTypeSkillCandidate, "sk_0123abcd", []byte(body)); err != nil {
			t.Errorf("valid personal Skill candidate rejected: %v; body=%s", err, body)
		}
	}
	invalid := []string{
		`{"scope":"project","status":"candidate","name":"x","description":"y","content":"z"}`,
		`{"scope":"personal","status":"unknown","name":"x","description":"y","content":"z"}`,
		`{"scope":"personal","status":"candidate","name":" x","description":"y","content":"z"}`,
		`{"scope":"personal","status":"candidate","name":"x","description":"y","content":"  "}`,
	}
	for _, body := range invalid {
		if err := ValidateObjectBody(ObjectTypeSkillCandidate, "sk_0123abcd", []byte(body)); err == nil {
			t.Errorf("invalid personal Skill candidate accepted: %s", body)
		}
	}
}

func TestValidatePersonalRuleCandidateRequiresPersonalScopeAndMemorySource(t *testing.T) {
	for _, status := range []string{RuleCandidatePending, RuleCandidateValidated, RuleCandidateActive} {
		body := []byte(`{"scope":"personal","status":"` + status + `","source_memory_id":"global","source_memory_revision":1}`)
		if err := ValidateObjectBody(ObjectTypeRuleCandidate, "r_abcdef01", body); err != nil {
			t.Errorf("valid rule candidate status %q rejected: %v", status, err)
		}
	}
	for name, test := range map[string]struct {
		id   string
		body string
	}{
		"missing source":          {"r_abcdef01", `{"scope":"personal","status":"candidate","source_memory_id":"","source_memory_revision":1}`},
		"wrong scope":             {"r_abcdef01", `{"scope":"project","status":"candidate","source_memory_id":"global","source_memory_revision":1}`},
		"wrong status":            {"r_abcdef01", `{"scope":"personal","status":"approved","source_memory_id":"global","source_memory_revision":1}`},
		"wrong id":                {"bad-id", `{"scope":"personal","status":"candidate","source_memory_id":"global","source_memory_revision":1}`},
		"missing source revision": {"r_abcdef01", `{"scope":"personal","status":"candidate","source_memory_id":"global","source_memory_revision":0}`},
	} {
		t.Run(name, func(t *testing.T) {
			if err := ValidateObjectBody(ObjectTypeRuleCandidate, test.id, []byte(test.body)); err == nil {
				t.Fatal("invalid rule candidate was accepted")
			}
		})
	}
}
