package project_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/watch/project"
)

// Reduced MyItmoApi fixtures/bars and the synthetic BarsRecordbookMapperTest
// journal. Assertions below mirror MarkDiffTest, not raw JSON equality.
const (
	currentUser = `{"login":"123456","selected_year":"2025/2026","selected_term":0}`
	mark        = `{"checkpoint_plan_id":8,"checkpoint_id":6,"mark":7.5,"is_absent":false}`
	statement   = `{"student_login":"123456","checkpoint_plan_id":8,"attempt":2,"is_active":true,"is_invalid":false,"course":false,"is_absent":false,"mark_string":"Хор., B"}`
	journal     = `{"students":[{"student_login":"123456","marks":{"regular":[` + mark + `],"total":17.5,
        "final":{"checkpoint_plan_id":8,"checkpoint_id":9,"mark":10,"is_absent":false},
        "additional":{"checkpoint_plan_id":8,"checkpoint_id":null,"mark":2,"is_absent":false},
        "active_approvals":[` + statement + `]}}],
        "headers":{"plan":{"id":8,"year":"2025/2026","has_course_project":false,
          "regular_checkpoints":[{"id":5,"sub_checkpoints":[{"id":6}]}],"final_checkpoint":{"id":9}},
          "type":"flow","identifier":"a/b"}}`
)

var reference = project.BarsReference{PlanID: 8, Type: "flow", Identifier: "a/b"}

func spring(t *testing.T) project.BarsPeriod {
	t.Helper()
	p, err := project.SelectedBarsPeriod(123456, 2025, 2, ok(currentUser))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestBarsSelectedPeriodAndFirstFlowPerPlan(t *testing.T) {
	for _, bad := range []string{
		strings.Replace(currentUser, "123456", "654321", 1),
		strings.Replace(currentUser, "2025/2026", "2026/2027", 1),
		strings.Replace(currentUser, `,"selected_term":0`, "", 1),
		strings.Replace(currentUser, `"selected_term":0`, `"selected_term":2`, 1),
	} {
		if _, err := project.SelectedBarsPeriod(123456, 2025, 2, ok(bad)); err == nil {
			t.Fatal("wrong owner or period")
		}
	}
	ds := ok(`[{"id":90,"terms":[2,4],"checkpoint_plan_ids":[8,8,7]},{"checkpoint_plan_ids":[9]}]`)
	gs := ok(`[{"type":"flow","identifier":"a/b","checkpoint_plan_ids":[8]},
             {"type":"group","identifier":"next","checkpoint_plan_ids":[8,9]}]`)
	got, err := project.BarsReferences(ds, gs)
	if err != nil || !slices.Equal(got, []project.BarsReference{reference, {PlanID: 9, Type: "group", Identifier: "next"}}) {
		t.Fatal("wrong plan selection")
	}
	if refs, err := project.BarsReferences(ds, ok("[]")); err != nil || len(refs) != 0 {
		t.Fatal("no group must mean no journal")
	}
	if _, err := project.BarsReferences(ds, project.Reply{Status: 401}); err == nil {
		t.Fatal("a failed catalog is not an empty list")
	}
}

func observe(t *testing.T, old project.BarsPlan, raw string, want bool) project.BarsPlan {
	t.Helper()
	next, changed, err := old.Observe(spring(t), reference, ok(raw))
	if err != nil || changed != want {
		t.Fatalf("changed=%t want=%t err=%v", changed, want, err)
	}
	return next
}

func TestBarsCheckpointsAndStatements(t *testing.T) {
	old := observe(t, project.BarsPlan{}, journal, false)
	for _, tc := range []struct {
		from, to string
		hint     bool
	}{
		{"17.5", "99.5", false},                        // total is not an event
		{"7.5", "7.504", false}, {"7.5", "7.51", true}, // nested regular checkpoint
		{`"mark":10`, `"mark":0`, true}, {`"mark":2`, `"mark":3`, true}, // final and extra
		{`"is_absent":false`, `"is_absent":true`, true},
		{"Хор., B", " 4 / b ", false}, {"Хор., B", "Отл., A", true},
		{`"attempt":2`, `"attempt":3`, true},
		{statement, "", false}, {statement, statement + "," + strings.Replace(statement, "Хор., B", "Отл., A", 1), false},
	} {
		observe(t, old, strings.Replace(journal, tc.from, tc.to, 1), tc.hint)
	}
	older := strings.NewReplacer(`"attempt":2`, `"attempt":1`, "Хор., B", "Неуд., FX").Replace(statement)
	observe(t, old, strings.Replace(journal, statement, older+","+statement, 1), false)
	observe(t, old, strings.Replace(journal, statement, statement+","+older, 1), false)
	for _, flag := range []string{"is_invalid", "course"} {
		invalid := strings.NewReplacer(`"attempt":2`, `"attempt":3`, `"`+flag+`":false`, `"`+flag+`":true`, "Хор., B", "Отл., A").Replace(statement)
		observe(t, old, strings.Replace(journal, statement, invalid+","+statement, 1), false)
	}
	absent := strings.NewReplacer(`"is_absent":false`, `"is_absent":true`, `"Хор., B"`, "null").Replace(statement)
	observe(t, old, strings.Replace(journal, statement, absent, 1), true)
	vanished := observe(t, old, strings.Replace(journal, mark, "", 1), false)
	observe(t, vanished, journal, false)
	fresh := observe(t, project.BarsPlan{}, strings.Replace(journal, mark, "", 1), false)
	observe(t, fresh, strings.Replace(journal, "7.5", "0", 1), true)
	autumn, err := project.SelectedBarsPeriod(123456, 2025, 1, ok(strings.Replace(currentUser, `"selected_term":0`, `"selected_term":1`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	if _, hint, err := old.Observe(autumn, reference, ok(strings.Replace(journal, "7.5", "8", 1))); err != nil || hint {
		t.Fatal("changed half is a baseline")
	}
}

func TestBarsIncompleteJournalNeverReplacesThePreviousPlan(t *testing.T) {
	old := observe(t, project.BarsPlan{}, journal, false)
	replace := func(from, to string) project.Reply { return ok(strings.Replace(journal, from, to, 1)) }
	deep := `{"id":6}`
	for i := range 19 {
		deep = fmt.Sprintf(`{"id":%d,"sub_checkpoints":[%s]}`, i+100, deep)
	}
	for i, bad := range []project.Reply{
		{Status: 401, Body: []byte(journal)}, ok("null"), ok(`{"students":[]}`),
		replace("123456", "999999"), replace("2025/2026", "2026/2027"),
		replace("flow", "group"), replace("a/b", "other"), replace(`"id":8`, `"id":3`),
		replace(`"has_course_project":false`, `"has_course_project":true`),
		replace(`"total":17.5`, `"total":null`), replace(`"mark":7.5`, `"mark":null`),
		replace(`"checkpoint_plan_id":8`, `"checkpoint_plan_id":9`), replace(mark, mark+","+mark),
		replace(`"id":6`, `"id":5`), replace(`"id":6`, `"id":12`),
		replace(`"students":[`, `"students":[{},`),
		replace(`{"id":6}`, deep),
	} {
		next, hint, err := old.Observe(spring(t), reference, bad)
		if err == nil || hint || strings.Contains(err.Error(), "123456") {
			t.Fatalf("accepted or echoed bad journal %d", i)
		}
		observe(t, next, strings.Replace(journal, "7.5", "8", 1), true)
	}
}
