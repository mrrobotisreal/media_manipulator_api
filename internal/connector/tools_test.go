package connector

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// MM209: tools/list over a real MCP client is the generated list: the read
// group, one tool per studio op, and propose_plan, each with a title and
// annotations.
func TestToolsListIsTheGeneratedList(t *testing.T) {
	rg := newRig(t, rigOpts{})
	tk := rg.connect("site-op")
	cs, err := rg.mcpSession(tk.Access)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	list, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
		if tool.Title == "" || tool.Annotations == nil {
			t.Errorf("%s lacks a title or annotations", tool.Name)
		}
	}
	// The SDK lists tools sorted by name: a deterministic order, as the
	// specification asks.
	var want []string
	for _, d := range rg.s.toolDefs {
		want = append(want, d.Name)
	}
	sort.Strings(want)
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("tools/list = %v\nwant %v", names, want)
	}
	for _, must := range []string{"split", "trim", "move_clip", "delete_clip", "cut_range", "grade", "apply_look", "set_transition",
		"set_transform", "set_keyframes", "set_canvas", "add_title", "set_caption_style", "set_caption_words", "set_speed",
		"freeze_frame", "audio_preset", "set_volume", "set_ducking", "add_marker", "add_clip"} {
		if !strings.Contains(","+strings.Join(names, ",")+",", ","+must+",") {
			t.Errorf("ticket decision 1 tool %s is missing", must)
		}
	}
}

// Decision 2: one call is one edits command (one undo step), whatever the
// number of items; its summary is the app's label or the tool's title; the
// command names the tool, its group and the app.
func TestOneCallIsOneEditsCommand(t *testing.T) {
	rg := newRig(t, rigOpts{})
	tk := rg.connect("site-op")
	tab := rg.openTab("site-op", "Project: Demo")
	cs, err := rg.mcpSession(tk.Access)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	out, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "split", Arguments: map[string]any{
		"edits": []any{map[string]any{"clipId": "c1", "at": 2}, map[string]any{"clipId": "c2", "at": 7}}, "summary": "Cut at the beats"}})
	if err != nil || out.IsError {
		t.Fatalf("split = %v %+v", err, out)
	}
	out, err = cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "grade", Arguments: map[string]any{
		"edits": []any{map[string]any{"clipIds": "all", "lumetri": map[string]any{"saturation": 1.2}}}}})
	if err != nil || out.IsError {
		t.Fatalf("grade = %v %+v", err, out)
	}
	tab.mu.Lock()
	defer tab.mu.Unlock()
	if len(tab.edits) != 2 {
		t.Fatalf("%d edits commands, want 2", len(tab.edits))
	}
	var ops []map[string]any
	_ = json.Unmarshal(tab.edits[0].Ops, &ops)
	if len(ops) != 2 || ops[0]["op"] != "split" || ops[1]["clipId"] != "c2" || tab.edits[0].Summary != "Cut at the beats" {
		t.Fatalf("split command %+v %s", tab.edits[0], tab.edits[0].Ops)
	}
	// No summary from the app: the tab labels the step with the tool's
	// translated name, so the command carries none.
	if tab.edits[1].Summary != "" {
		t.Fatalf("summary without one from the app = %q", tab.edits[1].Summary)
	}
	if strings.Join(tab.tools, " ") != "split/cut grade/look" {
		t.Fatalf("tool/group on the commands = %v", tab.tools)
	}
	if calls := rg.store.Calls(); calls[len(calls)-2].OpsCount != 2 {
		t.Fatalf("call record ops = %+v", calls)
	}
}

// Acceptance 2: a call over 24 operations is refused before it reaches the tab
// and spends nothing.
func TestCallOver24OpsRefused(t *testing.T) {
	rg := newRig(t, rigOpts{public: true, freeCalls: 20})
	tk := rg.connect("site-free")
	tab := rg.openTab("site-free", "Project: Demo")
	cs, err := rg.mcpSession(tk.Access)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	edits := make([]any, MaxOpsPerCall+1)
	for i := range edits {
		edits[i] = map[string]any{"at": i, "label": "m"}
	}
	out, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "add_marker", Arguments: map[string]any{"edits": edits}})
	if err != nil || !out.IsError {
		t.Fatalf("25 ops = %v %+v", err, out)
	}
	tab.mu.Lock()
	n := len(tab.edits)
	tab.mu.Unlock()
	if n != 0 {
		t.Fatal("a 25-op call reached the tab")
	}
	if c := rg.accounts.count(freeUserID); c != 0 {
		t.Fatalf("a refused call spent %d", c)
	}
	// Exactly 24 goes through.
	out, err = cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "add_marker", Arguments: map[string]any{"edits": edits[:MaxOpsPerCall]}})
	if err != nil || out.IsError {
		t.Fatalf("24 ops = %v %+v", err, out)
	}
}

// Decision 6: with no tab open every tool says "Open the project in Darkroom
// first"; get_transcript and propose_plan reach the tab; list_projects lists
// the open tabs only.
func TestReadAndPlanTools(t *testing.T) {
	rg := newRig(t, rigOpts{})
	tk := rg.connect("site-op")
	cs, err := rg.mcpSession(tk.Access)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	for _, name := range []string{ToolGetProject, ToolGetTranscript, ToolListProjects, "add_marker", ToolProposePlan} {
		args := map[string]any{}
		switch name {
		case "add_marker":
			args = map[string]any{"edits": []any{map[string]any{"at": 1, "label": "x"}}}
		case ToolProposePlan:
			args = map[string]any{"steps": []string{"one"}}
		}
		out, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil || !out.IsError || !strings.Contains(toolText(out), "Open the project in Darkroom first") {
			t.Errorf("%s with no tab = %v %+v", name, err, out)
		}
	}
	tab := rg.openTab("site-op", "Project: Demo")
	out, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: ToolGetTranscript, Arguments: map[string]any{"fromSeconds": 0}})
	if err != nil || out.IsError || !strings.Contains(toolText(out), "<document>\nq1 0.0-2.0: Hello there") {
		t.Fatalf("get_transcript = %v %+v", err, out)
	}
	out, err = cs.CallTool(context.Background(), &mcp.CallToolParams{Name: ToolGetTranscript, Arguments: map[string]any{"fromSeconds": 5, "toSeconds": 2}})
	if err != nil || !out.IsError {
		t.Fatalf("reversed window = %v %+v", err, out)
	}
	out, err = cs.CallTool(context.Background(), &mcp.CallToolParams{Name: ToolListProjects, Arguments: map[string]any{}})
	if err != nil || out.IsError || !strings.Contains(toolText(out), "project id p1") || !strings.Contains(toolText(out), "the tools act on this one") {
		t.Fatalf("list_projects = %v %+v", err, out)
	}
	out, err = cs.CallTool(context.Background(), &mcp.CallToolParams{Name: ToolProposePlan, Arguments: map[string]any{
		"title": "Tighten", "steps": []string{"Cut the pause at 0:04", "  Add a title‮  ", "Grade warm"}}})
	if err != nil || out.IsError {
		t.Fatalf("propose_plan = %v %+v", err, out)
	}
	tab.mu.Lock()
	defer tab.mu.Unlock()
	if len(tab.plans) != 1 || len(tab.plans[0]) != 3 || tab.plans[0][1] != "Add a title" || len(tab.edits) != 0 {
		t.Fatalf("plans %v edits %d", tab.plans, len(tab.edits))
	}
}

// Decision 3: Stop ends the link at once; later calls fail with a reason the
// model can read until the user links a tab again; another user cannot stop
// someone's tab.
func TestStopEndsTheLinkAndLaterCallsFail(t *testing.T) {
	rg := newRig(t, rigOpts{public: true, freeCalls: 20})
	tk := rg.connect("site-op")
	tab := rg.openTab("site-op", "Project: Demo")
	cs, err := rg.mcpSession(tk.Access)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if out, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: ToolGetProject, Arguments: map[string]any{}}); err != nil || out.IsError {
		t.Fatalf("before stop: %v %+v", err, out)
	}
	tab.mu.Lock()
	linkID := tab.linkID
	tab.mu.Unlock()
	if res := rg.req("POST", "/api/connector/stop", "site-free", map[string]string{"linkId": linkID}); res.StatusCode != 404 {
		t.Fatalf("someone else's stop = %d", res.StatusCode)
	}
	if res := rg.req("POST", "/api/connector/stop", "site-op", map[string]string{"linkId": linkID}); res.StatusCode != 200 {
		t.Fatalf("stop = %d %s", res.StatusCode, readAll(res))
	}
	select {
	case <-tab.done:
	case <-time.After(3 * time.Second):
		t.Fatal("the link stayed open after Stop")
	}
	tab.mu.Lock()
	stopped := tab.stopped
	tab.mu.Unlock()
	if !stopped {
		t.Fatal("the tab was not told it was stopped")
	}
	out, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "add_marker", Arguments: map[string]any{"edits": []any{map[string]any{"at": 1, "label": "x"}}}})
	if err != nil || !out.IsError || !strings.Contains(toolText(out), "pressed Stop") {
		t.Fatalf("after stop = %v %+v", err, out)
	}
	if res := rg.req("POST", "/api/connector/stop", "site-op", map[string]string{"linkId": linkID}); res.StatusCode != 404 {
		t.Fatalf("a second stop = %d", res.StatusCode)
	}
	// Linking again (the user's "Let AI apps work here again") lifts it.
	rg.openTab("site-op", "Project: Demo")
	if out, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: ToolGetProject, Arguments: map[string]any{}}); err != nil || out.IsError {
		t.Fatalf("after relinking: %v %+v", err, out)
	}
}

// Acceptance 2 (MM209's routes): while MCP_PUBLIC is false, a non-operator gets
// gin's own 404 on Stop and on the status that carries the address.
func TestNewRoutesAre404ForNonOperatorsWhileNotPublic(t *testing.T) {
	rg := newRig(t, rigOpts{public: false})
	for _, p := range []struct{ method, path string }{{"POST", "/api/connector/stop"}, {"GET", "/api/connector/status"}} {
		res := rg.req(p.method, p.path, "site-free", map[string]string{"linkId": "x"})
		if body := readAll(res); res.StatusCode != 404 || body != notFoundBody {
			t.Errorf("%s %s = %d %q", p.method, p.path, res.StatusCode, body)
		}
	}
	// The operator sees the switch's state and the address.
	var st struct {
		Public  bool
		Address string
	}
	_ = json.NewDecoder(rg.req("GET", "/api/connector/status", "site-op", nil).Body).Decode(&st)
	if st.Public || st.Address != rg.s.Resource() {
		t.Fatalf("operator status %+v", st)
	}
	pub := newRig(t, rigOpts{public: true})
	_ = json.NewDecoder(pub.req("GET", "/api/connector/status", "site-free", nil).Body).Decode(&st)
	if !st.Public || st.Address != pub.s.Resource() {
		t.Fatalf("public status %+v", st)
	}
}
