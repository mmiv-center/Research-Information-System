package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/suyashkumar/dicom/pkg/tag"
)

// connectClient connects a new client (connection) to srv.
func connectClient(t *testing.T, srv *mcp.Server) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, serverTransport, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func syntheticSeries(patient, modality string) SeriesInfo {
	return SeriesInfo{
		PatientID: patient, PatientName: "Test^" + patient, Modality: modality, NumImages: 10,
		All: []TagAndValue{
			{Tag: tag.Modality, Value: []string{modality}, Type: "categorical"},
			{Tag: tag.PatientID, Value: []string{patient}, Type: "categorical"},
			{Tag: tag.StudyDate, Value: []string{"20240101"}, Type: "date"},
		},
	}
}

// writeData replaces the imported data of the ror project in dir.
func writeData(t *testing.T, dir string, data map[string]map[string]SeriesInfo) {
	t.Helper()
	config, err := readConfig(filepath.Join(dir, ".ror", "config"))
	if err != nil {
		t.Fatal(err)
	}
	config.Data.Path = "synthetic"
	config.Data.DataInfo = data
	if !config.writeConfig() {
		t.Fatal("could not write config")
	}
}

// newTestSession starts the ror MCP server on an in-memory transport with a fresh
// ror project in a temporary working directory. If withData is true two synthetic
// studies (one CT, one MR series) are added to the project.
func newTestSession(t *testing.T, withData bool) *mcp.ClientSession {
	t.Helper()
	mcpMode = true
	input_dir = t.TempDir()
	cs := connectClient(t, newMCPServer())
	if res := callTool(t, cs, "project_init", map[string]any{"path": input_dir, "type": "bash"}); res.IsError {
		t.Fatalf("project_init failed: %s", text(res))
	}
	if withData {
		writeData(t, input_dir, map[string]map[string]SeriesInfo{
			"1.2.3.1": {"1.2.3.1.1": syntheticSeries("P1", "CT")},
			"1.2.3.2": {"1.2.3.2.1": syntheticSeries("P2", "MR")},
		})
	}
	return cs
}

func callTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: protocol error (expected a tool result): %v", name, err)
	}
	return res
}

func text(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

func structured(t *testing.T, res *mcp.CallToolResult) map[string]any {
	t.Helper()
	m, ok := res.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("no structured content in %s", text(res))
	}
	return m
}

func assertAlive(t *testing.T, cs *mcp.ClientSession) {
	t.Helper()
	if res := callTool(t, cs, "server_status", nil); res.IsError || structured(t, res)["status"] != "ok" {
		t.Fatalf("server not healthy: %s", text(res))
	}
}

func TestAllToolsHaveAnnotations(t *testing.T) {
	cs := newTestSession(t, false)
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if tool.Annotations == nil {
			t.Errorf("tool %s has no annotations", tool.Name)
		}
	}
}

func TestAmbiguousSelectDoesNotKillServer(t *testing.T) {
	cs := newTestSession(t, true)
	stmt := `SELECT series FROM study WHERE series named "A" has Modality = 'CT' also where series named "B" has Modality = 'CT'`
	for _, tool := range []string{"validate_select_statement", "set_new_select_statement"} {
		res := callTool(t, cs, tool, map[string]any{"select": stmt})
		if !res.IsError || !strings.Contains(text(res), "More than one rule matches") {
			t.Errorf("%s: expected an ambiguity error, got %s", tool, text(res))
		}
	}
	assertAlive(t, cs)
}

func TestSuggestWithoutData(t *testing.T) {
	cs := newTestSession(t, true)
	callTool(t, cs, "project_clear_data", map[string]any{"confirm": true})
	res := callTool(t, cs, "suggest_select_statement", nil)
	if res.IsError || !strings.Contains(text(res), "project_add_data") || structured(t, res)["select_statement"] == "" {
		t.Errorf("expected a generic example statement, got %s", text(res))
	}
	assertAlive(t, cs)
}

func TestSuggestWithData(t *testing.T) {
	cs := newTestSession(t, true)
	res := callTool(t, cs, "suggest_select_statement", nil)
	if res.IsError || structured(t, res)["select_statement"] == "" {
		t.Errorf("expected a suggestion, got %s", text(res))
	}
}

func TestSelectRoundTrip(t *testing.T) {
	cs := newTestSession(t, true)
	res := callTool(t, cs, "get_current_select_statement", nil)
	if res.IsError || !strings.Contains(text(res), "No select statement has been set yet") {
		t.Errorf("fresh project: %s", text(res))
	}
	res = callTool(t, cs, "set_new_select_statement", map[string]any{"select": "SELECT series FROM study WHERE series has Modality = 'CT'"})
	if res.IsError || structured(t, res)["match_count"] != 1.0 {
		t.Fatalf("set: %s", text(res))
	}
	res = callTool(t, cs, "get_current_select_statement", nil)
	if res.IsError || structured(t, res)["match_count"] != 1.0 {
		t.Errorf("get: %s", text(res))
	}
}

func TestSelectParseErrors(t *testing.T) {
	cs := newTestSession(t, true)
	res := callTool(t, cs, "set_new_select_statement", map[string]any{"select": "SELEKT garbage"})
	if !res.IsError || !strings.Contains(text(res), "parse error") {
		t.Errorf("set: expected parse error details, got %s", text(res))
	}
	res = callTool(t, cs, "set_new_select_statement", map[string]any{"select": "  "})
	if !res.IsError {
		t.Errorf("set: empty statement should be an error, got %s", text(res))
	}
	res = callTool(t, cs, "validate_select_statement", map[string]any{"select": "SELEKT garbage"})
	if res.IsError || structured(t, res)["match_count"] != 0.0 || !strings.Contains(text(res), "parse error") || !strings.Contains(text(res), "Error parsing select statement") {
		t.Errorf("validate: expected an invalid result, got %s", text(res))
	}
}

// Errors must arrive as tool results (isError) with a message, not as protocol errors
// caused by output schema violations.
func TestErrorsAreToolResults(t *testing.T) {
	cs := newTestSession(t, false)
	for _, c := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{"get_patients_info", nil, "project_add_data"},
		{"get_series_info", nil, "project_add_data"},
		{"get_series_tags", map[string]any{"series_instance_uids": []string{"1"}}, "project_add_data"},
		{"project_add_data", map[string]any{"path": "/does/not/exist"}, "does not exist"},
		{"project_clear_data", map[string]any{"confirm": false}, "Confirmation required"},
	} {
		res := callTool(t, cs, c.tool, c.args)
		if !res.IsError || !strings.Contains(text(res), c.want) {
			t.Errorf("%s: expected error containing %q, got %s", c.tool, c.want, text(res))
		}
	}
}

func TestSeriesTags(t *testing.T) {
	cs := newTestSession(t, true)
	res := callTool(t, cs, "get_series_tags", map[string]any{"series_instance_uids": []string{"1.2.3.1"}})
	if !res.IsError || !strings.Contains(text(res), "not StudyInstanceUIDs") {
		t.Errorf("study uid: expected a hint, got %s", text(res))
	}
	res = callTool(t, cs, "get_series_tags", map[string]any{"series_instance_uids": []string{"1.2.3.1.1"}})
	if res.IsError || !strings.Contains(text(res), `"name":"Modality"`) {
		t.Errorf("expected tag names, got %s", text(res))
	}
	// names are DICOM keywords, not the display names ("Study Date")
	res = callTool(t, cs, "get_series_tags", map[string]any{"series_instance_uids": []string{"1.2.3.1.1"}, "subset": "all"})
	if !strings.Contains(text(res), `"name":"StudyDate"`) || strings.Contains(text(res), `"Study Date"`) {
		t.Errorf("expected keyword StudyDate, got %s", text(res))
	}
}

func TestGetStudyInfoNameOptional(t *testing.T) {
	cs := newTestSession(t, true)
	res := callTool(t, cs, "get_study_info", nil)
	if res.IsError || structured(t, res)["total_records_found"] != 2.0 {
		t.Errorf("got %s", text(res))
	}
	res = callTool(t, cs, "get_study_info", map[string]any{"name": "P2"})
	if res.IsError || structured(t, res)["total_records_found"] != 1.0 {
		t.Errorf("filter: got %s", text(res))
	}
}

func TestTagResourceTemplates(t *testing.T) {
	cs := newTestSession(t, false)
	for uri, want := range map[string]string{
		"embedded:tag/0008/0020":     "StudyDate",
		"embedded:tagname/StudyDate": "0008,0020",
	} {
		res, err := cs.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: uri})
		if err != nil {
			t.Errorf("%s: %v", uri, err)
			continue
		}
		if got := res.Contents[0].Text; got != want {
			t.Errorf("%s: got %q, want %q", uri, got, want)
		}
	}
}

func TestPromptsRequireArguments(t *testing.T) {
	cs := newTestSession(t, false)
	_, err := cs.GetPrompt(context.Background(), &mcp.GetPromptParams{Name: "ror_process_data", Arguments: map[string]string{"directory": "/data"}})
	if err == nil || !strings.Contains(err.Error(), "work_folder") {
		t.Errorf("expected missing argument error, got %v", err)
	}
	res, err := cs.GetPrompt(context.Background(), &mcp.GetPromptParams{Name: "ror_process_data", Arguments: map[string]string{"directory": "/data", "work_folder": input_dir}})
	if err != nil || !strings.Contains(res.Messages[0].Content.(*mcp.TextContent).Text, "project_add_data") {
		t.Errorf("unexpected prompt result: %v %v", res, err)
	}
}

func TestDirectoryCompletion(t *testing.T) {
	cs := newTestSession(t, false)
	res, err := cs.Complete(context.Background(), &mcp.CompleteParams{
		Ref:      &mcp.CompleteReference{Type: "ref/prompt", Name: "ror_analyze_data"},
		Argument: mcp.CompleteParamsArgument{Name: "directory", Value: input_dir + "/"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// project_init with type bash creates no sub directories except the hidden .ror
	if len(res.Completion.Values) != 0 {
		t.Errorf("expected no visible sub directories, got %v", res.Completion.Values)
	}
	res, _ = cs.Complete(context.Background(), &mcp.CompleteParams{
		Ref:      &mcp.CompleteReference{Type: "ref/prompt", Name: "ror_analyze_data"},
		Argument: mcp.CompleteParamsArgument{Name: "directory", Value: input_dir + "/.r"},
	})
	if len(res.Completion.Values) != 1 || !strings.HasSuffix(res.Completion.Values[0], ".ror/") {
		t.Errorf("expected .ror/, got %v", res.Completion.Values)
	}
}

// The SELECT parser uses package globals, concurrent requests must not mix up results.
func TestConcurrentSelectValidation(t *testing.T) {
	cs := newTestSession(t, true)
	var wg sync.WaitGroup
	errs := make(chan string, 40)
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			stmt := "SELECT series FROM study WHERE series has Modality = 'CT'"
			if i%2 == 1 {
				stmt = "SELEKT nope"
			}
			res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "validate_select_statement", Arguments: map[string]any{"select": stmt}})
			if err != nil {
				errs <- err.Error()
				return
			}
			mc, _ := res.StructuredContent.(map[string]any)["match_count"].(float64)
			invalid := strings.Contains(text(res), "Error parsing select statement")
			if (i%2 == 0 && (mc != 1 || invalid)) || (i%2 == 1 && !invalid) {
				errs <- fmt.Sprintf("request %d: unexpected result %s", i, text(res))
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
}

func TestPatientLabelAndKey(t *testing.T) {
	for _, c := range []struct{ id, name, label string }{
		{"LIDC-IDRI-0132", "SIIM^Ravi", "LIDC-IDRI-0132-SIIM^Ravi"},
		{"13", "", "13"},
		{"13", "13", "13"},
		{"", "Doe^John", "Doe^John"},
	} {
		if got := patientLabel(c.id, c.name); got != c.label {
			t.Errorf("patientLabel(%q, %q) = %q, want %q", c.id, c.name, got, c.label)
		}
	}
	if patientKey("AB", "C") == patientKey("A", "BC") || patientKey("A-B", "") == patientKey("A", "B") {
		t.Error("patientKey collides for different patients")
	}
	if patientKey("X", "X") != patientKey("X", "") {
		t.Error("patientKey must treat a name equal to the id like an empty name (as patientLabel does)")
	}
}

// All tools must identify a patient the same way.
func TestPatientIdentityConsistentAcrossTools(t *testing.T) {
	cs := newTestSession(t, false)
	config, err := readConfig(filepath.Join(input_dir, ".ror", "config"))
	if err != nil {
		t.Fatal(err)
	}
	series := func(id, name string) SeriesInfo {
		return SeriesInfo{PatientID: id, PatientName: name, Modality: "CT", NumImages: 1,
			All: []TagAndValue{{Tag: tag.Modality, Value: []string{"CT"}, Type: "categorical"}}}
	}
	config.Data.Path = "synthetic"
	config.Data.DataInfo = map[string]map[string]SeriesInfo{
		"1.1": {"1.1.1": series("LIDC-IDRI-0132", "SIIM^Ravi")},
		"1.2": {"1.2.1": series("13", "13")}, // name equal to id
		"1.3": {"1.3.1": series("13", "")},   // same patient as above
		"1.4": {"1.4.1": series("AB", "C")},  // would collide with ("A","BC") without a separator
		"1.5": {"1.5.1": series("A", "BC")},
	}
	if !config.writeConfig() {
		t.Fatal("could not write config")
	}

	res := callTool(t, cs, "get_patients_info", nil)
	var got []string
	for _, p := range structured(t, res)["patients"].([]any) {
		got = append(got, p.(string))
	}
	want := []string{"13", "A-BC", "AB-C", "LIDC-IDRI-0132-SIIM^Ravi"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("patients = %v, want %v", got, want)
	}

	r, err := cs.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "embedded:numparticipants"})
	if err != nil || r.Contents[0].Text != fmt.Sprint(len(want)) {
		t.Errorf("numparticipants = %v (%v), want %d", r, err, len(want))
	}

	// every label from get_patients_info works as a filter in get_study_info
	for _, label := range want {
		res := callTool(t, cs, "get_study_info", map[string]any{"name": label})
		if n := structured(t, res)["total_records_found"].(float64); n < 1 {
			t.Errorf("get_study_info(%q) found no studies", label)
		}
	}

	// matches carry the raw DICOM values, like get_study_info and get_series_info
	res = callTool(t, cs, "validate_select_statement", map[string]any{"select": "SELECT series FROM study WHERE series has Modality = 'CT'"})
	for _, group := range structured(t, res)["matches"].([]any) {
		m := group.([]any)[0].(map[string]any)
		if m["study_instance_uid"] == "1.1" && (m["patient_id"] != "LIDC-IDRI-0132" || m["patient_name"] != "SIIM^Ravi") {
			t.Errorf("match has patient_id=%v patient_name=%v", m["patient_id"], m["patient_name"])
		}
	}
}

func TestProjectInitSwitchesPerConnection(t *testing.T) {
	mcpMode = true
	input_dir = t.TempDir() // default working directory, not a project
	srv := newMCPServer()
	a, b := connectClient(t, srv), connectClient(t, srv)
	dirA := filepath.Join(t.TempDir(), "projectA") // does not exist yet
	dirB := t.TempDir()

	if res := callTool(t, a, "server_status", nil); structured(t, res)["status"] != "error" {
		t.Fatalf("default directory should not be a project: %s", text(res))
	}
	res := callTool(t, a, "project_init", map[string]any{"path": dirA, "type": "bash"})
	if res.IsError || !strings.Contains(text(res), "the folder was created") {
		t.Fatalf("project_init A: %s", text(res))
	}
	if res := callTool(t, b, "project_init", map[string]any{"path": dirB, "type": "bash"}); res.IsError {
		t.Fatalf("project_init B: %s", text(res))
	}
	realA, _ := filepath.EvalSymlinks(dirA)
	realB, _ := filepath.EvalSymlinks(dirB)
	writeData(t, realA, map[string]map[string]SeriesInfo{"1": {"1.1": syntheticSeries("P1", "CT")}})
	writeData(t, realB, map[string]map[string]SeriesInfo{
		"2": {"2.1": syntheticSeries("P2", "MR")},
		"3": {"3.1": syntheticSeries("P3", "MR")},
	})

	studies := func(cs *mcp.ClientSession) float64 {
		return structured(t, callTool(t, cs, "server_status", nil))["studies"].(float64)
	}
	if studies(a) != 1 || studies(b) != 2 {
		t.Fatalf("connections see the wrong projects: a=%v b=%v", studies(a), studies(b))
	}
	// a select statement saved by one connection goes to its own project
	callTool(t, b, "set_new_select_statement", map[string]any{"select": "SELECT series FROM study WHERE series has Modality = 'MR'"})
	if res := callTool(t, a, "get_current_select_statement", nil); !strings.Contains(text(res), "No select statement has been set yet") {
		t.Errorf("connection a sees the select statement of b: %s", text(res))
	}
	if res := callTool(t, b, "get_current_select_statement", nil); structured(t, res)["match_count"] != 2.0 {
		t.Errorf("connection b: %s", text(res))
	}
	// switch a to the existing project of b
	res = callTool(t, a, "project_init", map[string]any{"path": dirB, "type": "bash"})
	if res.IsError || !strings.Contains(text(res), "Switched this connection") || studies(a) != 2 {
		t.Errorf("switching to an existing project: %s", text(res))
	}
	if r := callTool(t, a, "roots_list", nil); !strings.Contains(text(r), realB) {
		t.Errorf("roots_list: %s", text(r))
	}
	// resources follow the connection too
	r, err := a.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "embedded:numstudies"})
	if err != nil || r.Contents[0].Text != "2" {
		t.Errorf("numstudies for a: %v %v", r, err)
	}
}

func TestProjectInitRejectsFile(t *testing.T) {
	cs := newTestSession(t, false)
	res := callTool(t, cs, "project_init", map[string]any{"path": filepath.Join(input_dir, ".ror", "config"), "type": "bash"})
	if !res.IsError || !strings.Contains(text(res), "not a folder") {
		t.Errorf("got %s", text(res))
	}
}

func TestSeriesPaging(t *testing.T) {
	cs := newTestSession(t, false)
	data := map[string]map[string]SeriesInfo{}
	for i := 0; i < 250; i++ {
		data[fmt.Sprintf("1.%03d", i)] = map[string]SeriesInfo{fmt.Sprintf("1.%03d.1", i): syntheticSeries(fmt.Sprintf("P%d", i), "CT")}
	}
	writeData(t, input_dir, data)

	seen := map[string]bool{}
	cursor := ""
	pages := 0
	for {
		args := map[string]any{}
		if cursor != "" {
			args["cursor"] = cursor
		}
		res := callTool(t, cs, "get_series_info", args)
		if res.IsError {
			t.Fatalf("page %d: %s", pages, text(res))
		}
		m := structured(t, res)
		if m["total_records_found"] != 250.0 {
			t.Fatalf("total_records_found = %v", m["total_records_found"])
		}
		for _, entry := range m["series"].([]any) {
			uid := entry.(map[string]any)["series_instance_uid"].(string)
			if seen[uid] {
				t.Fatalf("series %s returned twice", uid)
			}
			seen[uid] = true
		}
		pages++
		next, _ := m["next_cursor"].(string)
		if next == "" {
			break
		}
		cursor = next
	}
	if pages != 3 || len(seen) != 250 {
		t.Errorf("got %d pages with %d series, want 3 pages with 250", pages, len(seen))
	}
	res := callTool(t, cs, "get_series_info", map[string]any{"limit": 1000})
	if m := structured(t, res); m["returned"] != 250.0 || m["next_cursor"] != nil {
		t.Errorf("limit 1000: returned=%v next=%v", m["returned"], m["next_cursor"])
	}
	res = callTool(t, cs, "get_series_info", map[string]any{"study_instance_uids": []string{"1.007", "1.008"}, "limit": 1})
	if m := structured(t, res); m["total_records_found"] != 2.0 || m["returned"] != 1.0 || m["next_cursor"] == nil {
		t.Errorf("filtered: %s", text(res))
	}
	if res := callTool(t, cs, "get_series_info", map[string]any{"cursor": "garbage"}); !res.IsError || !strings.Contains(text(res), "invalid cursor") {
		t.Errorf("invalid cursor: %s", text(res))
	}
}

func TestSeriesTagsPaging(t *testing.T) {
	cs := newTestSession(t, false)
	data := map[string]map[string]SeriesInfo{}
	var uids []string
	for i := 0; i < 25; i++ {
		uid := fmt.Sprintf("1.%02d.1", i)
		uids = append(uids, uid)
		data[fmt.Sprintf("1.%02d", i)] = map[string]SeriesInfo{uid: syntheticSeries(fmt.Sprintf("P%d", i), "CT")}
	}
	writeData(t, input_dir, data)
	request := append([]string{"9.9.9"}, uids...) // one unknown series
	request = append(request, uids[0])            // and a duplicate

	var got []string
	cursor := ""
	for page := 0; ; page++ {
		args := map[string]any{"series_instance_uids": request, "subset": "patient level"}
		if cursor != "" {
			args["cursor"] = cursor
		}
		res := callTool(t, cs, "get_series_tags", args)
		if res.IsError {
			t.Fatalf("page %d: %s", page, text(res))
		}
		m := structured(t, res)
		if nf := m["not_found"].([]any); len(nf) != 1 || nf[0] != "9.9.9" {
			t.Errorf("not_found = %v", nf)
		}
		for _, d := range m["data"].([]any) {
			got = append(got, d.(map[string]any)["series_instance_uid"].(string))
		}
		next, _ := m["next_cursor"].(string)
		if next == "" {
			break
		}
		cursor = next
	}
	// request order is kept, duplicates removed, 10 per page
	if strings.Join(got, ",") != strings.Join(uids, ",") {
		t.Errorf("got series %v, want %v", got, uids)
	}
}

func TestSeriesInfoOrder(t *testing.T) {
	cs := newTestSession(t, false)
	series := func(patient, date, time string, number int) SeriesInfo {
		s := syntheticSeries(patient, "MR")
		s.PatientName = ""
		s.SeriesNumber = number
		s.All = []TagAndValue{
			{Tag: tag.StudyDate, Value: []string{date}, Type: "date"},
			{Tag: tag.StudyTime, Value: []string{time}, Type: "categorical"},
		}
		return s
	}
	// UIDs are chosen so that sorting by UID would give a different order
	writeData(t, input_dir, map[string]map[string]SeriesInfo{
		"9.1": {"9.1.9": series("B", "20240101", "080000", 1)},
		"8.1": { // patient A, later study
			"8.1.1": series("A", "20240301", "090000", 3),
			"8.1.2": series("A", "20240301", "090000", 1),
		},
		"7.1": {"7.1.5": series("A", "20240301", "070000", 2)}, // same day, earlier
		"6.1": {"6.1.1": series("A", "20230101", "120000", 1)}, // patient A, first study
	})
	res := callTool(t, cs, "get_series_info", nil)
	var got []string
	for _, e := range structured(t, res)["series"].([]any) {
		got = append(got, e.(map[string]any)["series_instance_uid"].(string))
	}
	want := []string{"6.1.1", "7.1.5", "8.1.2", "8.1.1", "9.1.9"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("order = %v, want %v", got, want)
	}
}
