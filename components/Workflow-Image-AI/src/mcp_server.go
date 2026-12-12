package main

/*
   The following discussion worked:

   Notify mcp/ror that its root should be /Users/..../bla


*/

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/suyashkumar/dicom/pkg/tag"
)

// 1. Define an empty struct for tools with no parameters
type NoInput struct{}

// mcpToolMu serializes tool calls. The go-sdk dispatches requests concurrently but the
// SELECT parser (yyParse) keeps its state in package globals (ast, errorOnParse,
// errorMessages) and tools read/modify the shared .ror/config file.
// project_add_data is excluded because importing can take minutes and does not use
// the parser; it only writes the config at the very end.
var mcpToolMu sync.Mutex

// mcpSafetyMiddleware serializes tool calls and turns panics (including the ones raised
// by exitGracefully in mcpMode) into error results so that a single failing call
// does not terminate the server and with it the client session.
func mcpSafetyMiddleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (result mcp.Result, err error) {
		toolName := ""
		if ctr, ok := req.(*mcp.CallToolRequest); ok && ctr.Params != nil {
			toolName = ctr.Params.Name
		}
		if method == "tools/call" && toolName != "project_add_data" {
			mcpToolMu.Lock()
			defer mcpToolMu.Unlock()
		}
		defer func() {
			r := recover()
			if r == nil {
				return
			}
			var msg string
			if fe, ok := r.(mcpFatalError); ok {
				msg = fe.Error()
				log.Printf("error in %s %s: %s", method, toolName, msg)
			} else {
				msg = fmt.Sprintf("internal error: %v", r)
				log.Printf("recovered panic in %s %s: %v\n%s", method, toolName, r, debug.Stack())
			}
			if method == "tools/call" {
				result = &mcp.CallToolResult{
					IsError: true,
					Content: []mcp.Content{&mcp.TextContent{Text: msg}},
				}
				err = nil
				return
			}
			result, err = nil, errors.New(msg)
		}()
		return next(ctx, method, req)
	}
}

// notifyProgress sends a progress notification if the client asked for progress
// (provided a progress token). Failures are logged to stderr, never to stdout.
func notifyProgress(ctx context.Context, req *mcp.CallToolRequest, progress, total float64, message string) {
	token := req.Params.GetProgressToken()
	if token == nil {
		return
	}
	if err := req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{
		ProgressToken: token,
		Progress:      progress,
		Total:         total,
		Message:       message,
	}); err != nil {
		log.Printf("could not send progress notification: %v", err)
	}
}

func boolPtr(b bool) *bool { return &b }

// Tool annotations let clients decide which tools are safe to run without asking the user.
var (
	annReadOnly    = &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: boolPtr(false)}
	annWrite       = &mcp.ToolAnnotations{DestructiveHint: boolPtr(false), IdempotentHint: true, OpenWorldHint: boolPtr(false)}
	annOverwrite   = &mcp.ToolAnnotations{DestructiveHint: boolPtr(true), IdempotentHint: true, OpenWorldHint: boolPtr(false)}
	toolAnnotation = map[string]*mcp.ToolAnnotations{
		"roots_list":                   annReadOnly,
		"server_status":                annReadOnly,
		"get_patients_info":            annReadOnly,
		"get_study_info":               annReadOnly,
		"get_series_info":              annReadOnly,
		"get_series_tags":              annReadOnly,
		"get_current_select_statement": annReadOnly,
		"validate_select_statement":    annReadOnly,
		"suggest_select_statement":     {ReadOnlyHint: true, OpenWorldHint: boolPtr(false)}, // randomized search
		"project_init":                 annWrite,
		"project_add_data":             annWrite,
		"project_clear_data":           annOverwrite,
		"set_new_select_statement":     annOverwrite,
	}
)

func startMCP(useHttp string, rootFolder string) {
	// fatal errors in shared code must not call os.Exit while we serve clients
	mcpMode = true
	log.SetOutput(os.Stderr)
	// if the useHttp string is empty use stdin/stdout
	if useHttp == "" {
		log.Println("Starting MCP server using stdin/stdout")
	}

	// configure the directory that the server works in (default is the current directory)
	if rootFolder == "" {
		rootFolder = "."
	}
	if abs, err := filepath.Abs(rootFolder); err == nil {
		rootFolder = abs
	}
	input_dir = rootFolder
	log.Printf("Working directory: %s", input_dir)

	server := newMCPServer()

	// Serve over stdio, or streamable HTTP if -http is set.
	serveMCP(server, useHttp)
}

// newMCPServer creates the ror MCP server with all tools, prompts and resources.
// The working directory (input_dir) has to be set before.
func newMCPServer() *mcp.Server {
	opts := &mcp.ServerOptions{
		Instructions: "ror manages research PACS workflow projects. Each project is a folder with a .ror sub-folder. All tools work on the current project folder of this connection, which starts as " + input_dir + ". Several connections can work on different folders at the same time.\n" +
			"Typical workflow:\n" +
			"  1. project_init with the path of the project folder. It creates the project if needed and makes it the current project of this connection (also use it to switch to an existing project).\n" +
			"  2. project_add_data with a folder of DICOM files. Importing can take minutes, the tool reports progress.\n" +
			"  3. Explore the data with server_status, get_patients_info, get_study_info, get_series_info and get_series_tags.\n" +
			"  4. Design a select statement that picks the DICOM series or studies to process: suggest_select_statement proposes one, validate_select_statement tests one without saving it. The syntax is described in the resource embedded:select-grammar.\n" +
			"  5. Save the final statement with set_new_select_statement.\n" +
			"DICOM tag names and numbers can be looked up with the resource templates embedded:tag/{group}/{element} and embedded:tagname/{name}.",
		CompletionHandler: complete, // support completions by setting this handler
		InitializedHandler: func(ctx context.Context, req *mcp.InitializedRequest) {
			// forget the project folder of a connection when it closes
			go func() {
				req.Session.Wait()
				sessionDirs.Delete(req.Session)
			}()
		},
		Capabilities: &mcp.ServerCapabilities{
			Tools:     &mcp.ToolCapabilities{ListChanged: true},
			Prompts:   &mcp.PromptCapabilities{ListChanged: true},
			Resources: &mcp.ResourceCapabilities{ListChanged: true},
		},
	}

	server := mcp.NewServer(&mcp.Implementation{
		Name:        "ror",
		Title:       "Research PACS Workflow Tool",
		Description: "ROR is a tool to create workflows for the research picture archive and communication systems (PACS).",
		Version:     version,
		WebsiteURL:  "https://github.com/mmiv-center/Research-Information-System/tree/master/components/Workflow-Image-AI",
	}, opts)
	server.AddReceivingMiddleware(mcpSafetyMiddleware)

	mcp.AddTool[NoInput, *argsListTool](server, &mcp.Tool{
		Name:        "roots_list",
		Annotations: toolAnnotation["roots_list"],
		Description: "Show the current project folder of this connection (set with project_init).",
		OutputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"roots": {
					Type: "array",
					Items: &jsonschema.Schema{
						Type: "object",
						Properties: map[string]*jsonschema.Schema{
							"name": {Type: "string"},
							"uri":  {Type: "string"},
						},
					},
				},
			},
		},
	}, rootsListTool) // lists roots

	mcp.AddTool[*argsProjectInit, *result](server, &mcp.Tool{
		Name:        "project_init",
		Annotations: toolAnnotation["project_init"],
		Description: "Create a ror project in a folder, or switch to an existing ror project. The folder becomes the current project of this connection, all other tools work on it. The folder is created if it does not exist. Existing files are never overwritten. In a later step add data and trigger workflows for matching DICOM series or studies.",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"path": {
					Type:        "string",
					Description: "the project folder (absolute path, or relative to the server's default working directory)",
				},
				"type": {
					Type:        "string",
					Description: "project type: python, notebook, bash, webapp, or repo-url. Only used if a new project is created",
					Enum:        []any{"python", "notebook", "bash", "webapp", "repo-url"},
				},
			},
			Required: []string{"path", "type"},
		},
	}, projectTool)

	mcp.AddTool[any, *serverStatus](server, &mcp.Tool{
		Name:        "server_status",
		Annotations: toolAnnotation["server_status"],
		Description: "Check server health and loaded data summary.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, _ any) (*mcp.CallToolResult, *serverStatus, error) {
		_, config, err := openProject(req.Session, false)
		if err != nil {
			return nil, &serverStatus{Status: "error", Message: err.Error()}, nil
		}
		numSeries := 0
		for k := range config.Data.DataInfo {
			for range config.Data.DataInfo[k] {
				numSeries++
			}
		}

		return nil, &serverStatus{
			Status:   "ok",
			Version:  version,
			DataPath: config.Data.Path,
			Studies:  len(config.Data.DataInfo),
			Series:   numSeries,
		}, nil
	})

	mcp.AddTool[*argsConfirm, *resultDataCache](server, &mcp.Tool{
		Name:        "project_clear_data",
		Annotations: toolAnnotation["project_clear_data"],
		Description: "Delete all imported data references from the current ror project.",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"confirm": {Type: "boolean"},
			},
			Required: []string{"confirm"},
		},
	}, clearOutDataCacheTool) // returns structured output

	mcp.AddTool[*argsPath, *resultDataCache](server, &mcp.Tool{
		Name:        "project_add_data",
		Annotations: toolAnnotation["project_add_data"],
		Description: "Add a new data folder with DICOM series, studies and patients. Adding data will " +
			"require ror to parse the whole directory which takes some time. Progress notifications are " +
			"generated. Wait for this operation to finish before querying the resources again.",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"path": {Type: "string"},
			},
			Required: []string{"path"},
		},
	}, addDataCacheTool) // returns structured output

	mcp.AddTool[any, *resultPatients](server, &mcp.Tool{
		Name:        "get_patients_info",
		Annotations: toolAnnotation["get_patients_info"],
		Description: "Get detailed information about the list of patients or, in the context of a research study the list of participants.\n" +
			"\nReturns an object with a 'patients' property containing an array of patient labels. A label is the PatientID, followed by '-' and the PatientName if the name is set and differs from the id (e.g. 'LIDC-IDRI-0132-SIIM^Ravi'). get_study_info filters by the same label.",
		OutputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"message":             {Type: "string"},
				"total_records_found": {Type: "integer", Description: "number of series in all pages"},
				"returned":            {Type: "integer", Description: "number of series in this page"},
				"next_cursor":         {Type: "string", Description: "pass as cursor to get the next page, missing on the last page"},
				"not_found":           {Type: "array", Items: &jsonschema.Schema{Type: "string"}, Description: "requested SeriesInstanceUIDs that are not in the loaded data"},
				"patients": {
					Type:  "array",
					Items: &jsonschema.Schema{Type: "string"},
				},
			},
		},
	}, dataListPatients)
	mcp.AddTool[*args, *resultStudies](server, &mcp.Tool{
		Name:        "get_study_info",
		Annotations: toolAnnotation["get_study_info"],
		Description: "Get detailed information about the list of studies for a given patient or participant.\n" +
			"\nParameters:\n" +
			"- name: optional, a patient label from get_patients_info or a part of it (matches PatientID and PatientName). If empty or left out, studies for all patients are returned.\n" +
			"\nReturns an object with 'studies' property containing a map of study IDs to study information.",
		OutputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"message": {Type: "string"},
				"studies": {
					Type: "object",
					AdditionalProperties: &jsonschema.Schema{
						Type: "object",
						Properties: map[string]*jsonschema.Schema{
							"patient_id":        {Type: "string"},
							"patient_name":      {Type: "string"},
							"study_date":        {Type: "string"},
							"study_description": {Type: "string"},
						},
					},
				},
			},
		},
	}, dataListStudies)
	mcp.AddTool[*argsSeries, *resultSeriesInfo](server, &mcp.Tool{
		Name:        "get_series_info",
		Annotations: toolAnnotation["get_series_info"],
		Description: "Get detailed information about the list of image series.\n" +
			"\nParameters:\n" +
			"- study_instance_uids: List of StudyInstanceUID values to query. If empty, returns series for all studies.\n" +
			"- limit, cursor: the result is paged (100 series per page by default). If next_cursor is set call again with cursor=next_cursor for more.\n" +
			"\nReturns an array of series with properties such as PatientID, PatientName, StudyDate, SeriesNumber, SeriesDescription, Modality and number of images. " +
			"The series are sorted by patient, then the studies of a patient by date and time, then the series of a study by SeriesNumber.",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"study_instance_uids": {
					Type:        "array",
					Items:       &jsonschema.Schema{Type: "string"},
					Description: "List of study instance UIDs to get series for. If empty, returns series for all studies.",
				},
				"limit": {
					Type:        "integer",
					Description: "maximum number of series to return in this page (default 100, at most 1000)",
					Minimum:     jsonschema.Ptr(1.0),
				},
				"cursor": {
					Type:        "string",
					Description: "next_cursor of the previous response to get the next page. Leave out for the first page.",
				},
			},
		},
		OutputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"message":             {Type: "string"},
				"total_records_found": {Type: "integer", Description: "number of series in all pages"},
				"returned":            {Type: "integer", Description: "number of series in this page"},
				"next_cursor":         {Type: "string", Description: "pass as cursor to get the next page, missing on the last page"},
				"series": {
					Type:        "array",
					Description: "series sorted by patient, study date and time, study and SeriesNumber",
					Items: &jsonschema.Schema{
						Type: "object",
						Properties: map[string]*jsonschema.Schema{
							"patient_id":          {Type: "string"},
							"patient_name":        {Type: "string"},
							"study_date":          {Type: "string"},
							"study_instance_uid":  {Type: "string"},
							"series_number":       {Type: "integer"},
							"series_description":  {Type: "string"},
							"modality":            {Type: "string"},
							"number_of_images":    {Type: "integer"},
							"series_instance_uid": {Type: "string"},
						},
					},
				},
			},
		},
	}, dataListSeries)
	mcp.AddTool[*argsTagsList, *resultTagsBySeriesUID](server, &mcp.Tool{
		Name:        "get_series_tags",
		Annotations: toolAnnotation["get_series_tags"],
		Description: "Get a list of tags for DICOM series. Accepts a list of series instance UIDs and returns tags grouped by series UID. The result is paged (10 series per page by default, each series has about 100 tags with subset 'all'). If next_cursor is set call again with cursor=next_cursor for more. Use subset to reduce the size.",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"series_instance_uids": {
					Type:        "array",
					Items:       &jsonschema.Schema{Type: "string"},
					Description: "List of series instance UIDs to get tags for",
				},
				"subset": {
					Type:        "string",
					Description: "Subset of tags to return: 'all', 'patient level', 'study level', 'scanner', or 'scan parameter'",
					Enum:        []interface{}{"all", "patient level", "study level", "scanner", "scan parameter"},
					Default:     json.RawMessage(`"all"`),
				},
				"limit": {
					Type:        "integer",
					Description: "maximum number of series to return in this page (default 10, at most 50)",
					Minimum:     jsonschema.Ptr(1.0),
				},
				"cursor": {
					Type:        "string",
					Description: "next_cursor of the previous response to get the next page. Leave out for the first page.",
				},
			},
			Required: []string{"series_instance_uids"},
		},
		OutputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"message": {Type: "string"},
				"data": {
					Type: "array",
					Items: &jsonschema.Schema{
						Type: "object",
						Properties: map[string]*jsonschema.Schema{
							"series_instance_uid": {Type: "string"},
							"tags": {
								Type: "array",
								Items: &jsonschema.Schema{
									Type: "object",
									Properties: map[string]*jsonschema.Schema{
										"group":   {Type: "string"},
										"element": {Type: "string"},
										"value":   {Type: "string"},
										"name":    {Type: "string", Description: "DICOM keyword of the tag, empty for private tags"},
										"vr":      {Type: "string", Description: "kind of value as detected by ror (categorical, numeric, uid, ...), not the DICOM VR"},
									},
								},
							},
						},
					},
				},
			},
		},
	}, dataListTags)

	mcp.AddTool[any, *argsSelect](server, &mcp.Tool{
		Name:        "get_current_select_statement",
		Annotations: toolAnnotation["get_current_select_statement"],
		Description: "Get the current select statement used to filter the DICOM studies and series.",
		OutputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"message": {Type: "string"},
				"select_statement": {
					Type:        "string",
					Description: "The current select statement as a string.",
				},
				"match_count": {
					Type:        "integer",
					Description: "The number of matching jobs for the current select statement.",
				},
				"matches": {
					Type:        "array",
					Description: "The list of matching jobs for the current select statement. Each job includes patient name, patient ID, study instance UID, series instance UID and job number.",
					Items: &jsonschema.Schema{
						Type: "array",
						Items: &jsonschema.Schema{
							Type: "object",
							Properties: map[string]*jsonschema.Schema{
								"patient_name": {
									Type:        "string",
									Description: "The patient name (DICOM tag PatientName) associated with the matching job.",
								},
								"patient_id": {
									Type:        "string",
									Description: "The patient ID (DICOM tag PatientID) associated with the matching job.",
								},
								"study_instance_uid": {
									Type:        "string",
									Description: "The study instance UID (DICOM tag StudyInstanceUID) associated with the matching job.",
								},
								"series_instance_uid": {
									Type:        "string",
									Description: "The series instance UID (DICOM tag SeriesInstanceUID) associated with the matching job.",
								},
								"job_number": {
									Type:        "integer",
									Description: "The job number associated with the matching job.",
								},
							},
						},
					},
				},
			},
		},
	}, showSelectTool) // support completions
	mcp.AddTool[*setSelectMessage, *argsSelect](server, &mcp.Tool{
		Name:        "set_new_select_statement",
		Annotations: toolAnnotation["set_new_select_statement"],
		Description: "Set a new select statement.",
		OutputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"message":          {Type: "string"},
				"select_statement": {Type: "string"},
				"match_count":      {Type: "integer"},
				"matches": {
					Type: "array",
					Items: &jsonschema.Schema{
						Type: "array",
						Items: &jsonschema.Schema{
							Type: "object",
							Properties: map[string]*jsonschema.Schema{
								"patient_name": {
									Type:        "string",
									Description: "The patient name (DICOM tag PatientName) associated with the matching job.",
								},
								"patient_id": {
									Type:        "string",
									Description: "The patient ID (DICOM tag PatientID) associated with the matching job.",
								},
								"study_instance_uid": {
									Type:        "string",
									Description: "The study instance UID (DICOM tag StudyInstanceUID) associated with the matching job.",
								},
								"series_instance_uid": {
									Type:        "string",
									Description: "The series instance UID (DICOM tag SeriesInstanceUID) associated with the matching job.",
								},
								"job_number": {
									Type:        "integer",
									Description: "The job number associated with the matching job.",
								},
							},
						},
					},
				},
			},
		},
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"select": {
					Type:        "string",
					Description: "The select statement as a string.",
					Examples: []interface{}{
						"SELECT series FROM study WHERE Modality = 'MR' AND SeriesDescription regexp 'T1'",
						"SELECT series FROM study WHERE Modality regexp '(MR|CT)'",
						"SELECT series FROM study WHERE series named \"Diffusion\" has Modality = 'MR'",
						"SELECT series FROM study WHERE series named \"Diffusion\" has Modality = 'MR' also where series named \"T1\" has SeriesDescription regexp '^Anat'",
						`Select patient
  from study
    where series named "T1" has
      ClassifyType containing T1 
    and 
      SeriesDescription regexp "^A" 
  also
    where series named "DIFF" has
      ClassifyType containing DIFFUSION
  also
    where series named "REST" has 
      ClassifyType containing RESTING 
    and 
      NumImages > 10  
    and 
      not(NumImages > 200)`,
					},
				},
			},
			Required: []string{"select"},
		},
	}, setSelectTool) // support completions

	mcp.AddTool[*setSelectMessage, *argsSelect](server, &mcp.Tool{
		Name:        "validate_select_statement",
		Annotations: toolAnnotation["validate_select_statement"],
		Description: "Validate a SELECT statement syntax without executing it. Returns detailed error messages and suggestions.",
		InputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"select": {Type: "string"},
			},
			Required: []string{"select"},
		},
	}, validateSelectStatementTool)

	mcp.AddTool[NoInput, *argsSelect](server, &mcp.Tool{
		Name:        "suggest_select_statement",
		Annotations: toolAnnotation["suggest_select_statement"],
		Description: "Suggest a SELECT statement for the currently loaded data.",
		OutputSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"message": {Type: "string"},
				"select_statement": {
					Type:        "string",
					Description: "A suggested select statement as a string.",
				},
				"match_count": {
					Type:        "integer",
					Description: "The number of matching jobs for the suggested select statement.",
				},
				"matches": {
					Type: "array",
					Items: &jsonschema.Schema{
						Type: "array",
						Items: &jsonschema.Schema{
							Type: "object",
							Properties: map[string]*jsonschema.Schema{
								"patient_name": {
									Type:        "string",
									Description: "The patient name (DICOM tag PatientName) associated with the matching job.",
								},
								"patient_id": {
									Type:        "string",
									Description: "The patient ID (DICOM tag PatientID) associated with the matching job.",
								},
								"study_instance_uid": {
									Type:        "string",
									Description: "The study instance UID (DICOM tag StudyInstanceUID) associated with the matching job.",
								},
								"series_instance_uid": {
									Type:        "string",
									Description: "The series instance UID (DICOM tag SeriesInstanceUID) associated with the matching job.",
								},
								"job_number": {
									Type:        "integer",
									Description: "The job number associated with the matching job.",
								},
							},
						},
					},
				},
			},
		},
	}, suggestSelectStatementTool)

	server.AddPrompt(&mcp.Prompt{Name: "ror_process_data",
		Description: "Workflow to create a new ROR project from a folder with DICOM images.",
		Arguments: []*mcp.PromptArgument{
			{
				Name:        "directory",
				Title:       "Data Directory",
				Description: "Directory with DICOM images to process.",
				Required:    true,
			},
			{
				Name:        "work_folder",
				Title:       "Work Folder",
				Description: "Work folder to store the database in.",
				Required:    true,
			},
		},
	}, createNewRORDatabase)

	server.AddPrompt(&mcp.Prompt{Name: "ror_analyze_data",
		Description: "Workflow to summarize information about DICOM data in a folder.",
		Arguments: []*mcp.PromptArgument{
			{
				Name:        "directory",
				Title:       "Data Directory",
				Description: "Directory with DICOM images to process.",
				Required:    true,
			},
		},
	}, analyzeDICOMData)

	server.AddPrompt(&mcp.Prompt{Name: "ror_get_test_dicom_data",
		Description: "Workflow to download some test DICOM data using git.",
		Arguments: []*mcp.PromptArgument{
			{
				Name:        "directory",
				Title:       "Data Directory",
				Description: "Directory to store the DICOM images.",
				Required:    true,
			},
		},
	}, downloadDICOMData)

	server.AddPrompt(&mcp.Prompt{Name: "ror_search_for_dicom_data",
		Description: "Workflow to find and download DICOM files for specific body parts, modalities and use cases.",
		Arguments: []*mcp.PromptArgument{
			{
				Name:        "directory",
				Title:       "Data Directory",
				Description: "Directory to store the DICOM images.",
				Required:    true,
			},
			{
				Name:        "criteria",
				Title:       "Search Criteria",
				Description: "Criteria for searching DICOM data.",
				Required:    true,
			},
		},
	}, searchDICOMData)

	server.AddPrompt(&mcp.Prompt{Name: "ror_design_select_statement",
		Description: "Workflow to design a select statement for a given database.",
		Arguments: []*mcp.PromptArgument{
			{
				Name:        "directory",
				Title:       "Working Directory",
				Description: "Ror directory with imported DICOM files to test the select statement with.",
				Required:    true,
			},
		},
	}, designSelectStatement)

	// Add an embedded resource.
	server.AddResource(&mcp.Resource{
		Name:     "info",
		MIMEType: "text/plain",
		URI:      "embedded:info",
	}, embeddedResource)
	server.AddResource(&mcp.Resource{
		Name: "data",
		//MIMEType: "text/plain",
		MIMEType: "application/json",
		URI:      "embedded:data",
	}, embeddedResource)
	server.AddResource(&mcp.Resource{
		Name:     "numstudies",
		MIMEType: "text/plain",
		URI:      "embedded:numstudies",
	}, embeddedResource)
	server.AddResource(&mcp.Resource{
		Name:     "numseries",
		MIMEType: "text/plain",
		URI:      "embedded:numseries",
	}, embeddedResource)
	server.AddResource(&mcp.Resource{
		Name:     "numimages",
		MIMEType: "text/plain",
		URI:      "embedded:numimages",
	}, embeddedResource)
	server.AddResource(&mcp.Resource{
		Name:     "numparticipants",
		MIMEType: "text/plain",
		URI:      "embedded:numparticipants",
	}, embeddedResource)
	server.AddResourceTemplate(&mcp.ResourceTemplate{
		Name:        "tag",
		Description: "Get the DICOM tag name for a tag group and element given as 4 hex digits each. Example: embedded:tag/0008/0020 returns StudyDate",
		MIMEType:    "text/plain",
		URITemplate: "embedded:tag/{group}/{element}",
	}, embeddedResource)
	server.AddResourceTemplate(&mcp.ResourceTemplate{
		Name:        "tagname",
		Description: "Get the DICOM tag group,element (hex) for a DICOM tag keyword. Example: embedded:tagname/StudyDate returns 0008,0020",
		MIMEType:    "text/plain",
		URITemplate: "embedded:tagname/{name}",
	}, embeddedResource)
	server.AddResource(&mcp.Resource{
		Name:        "select-grammar",
		Description: "Complete SELECT statement grammar and syntax documentation",
		MIMEType:    "text/markdown",
		URI:         "embedded:select-grammar",
	}, embeddedResource)

	return server
}

func serveMCP(server *mcp.Server, useHttp string) {
	if useHttp != "" {
		handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
			return server
		}, &mcp.StreamableHTTPOptions{
			// reject cross-origin browser requests (a web page cannot drive this server)
			CrossOriginProtection: http.NewCrossOriginProtection(),
		})
		if host, _, err := net.SplitHostPort(useHttp); err != nil || (host != "127.0.0.1" && host != "localhost" && host != "::1") {
			log.Printf("Warning: the MCP HTTP endpoint %s has no authentication. Anyone who can reach it can read the DICOM metadata in %s. Prefer 127.0.0.1:<port>.", useHttp, input_dir)
		}
		log.Printf("MCP handler listening at %s", useHttp)
		if err := http.ListenAndServe(useHttp, handler); err != nil {
			log.Fatalf("MCP HTTP server failed: %v", err)
		}
	} else {
		// stdout carries the JSON-RPC stream. Keep the real stdout for the transport and
		// point os.Stdout at stderr so that any fmt.Print* in shared code cannot corrupt it.
		realStdout := os.Stdout
		os.Stdout = os.Stderr
		var t mcp.Transport = &mcp.IOTransport{Reader: os.Stdin, Writer: realStdout}
		if mcp_verbose {
			// logs every message, this includes patient information from the DICOM headers
			t = &mcp.LoggingTransport{Transport: t, Writer: os.Stderr}
		}
		if err := server.Run(context.Background(), t); err != nil {
			log.Printf("Server failed: %v", err)
		}
	}

}

// errNoData is returned by tools that need imported DICOM data.
var errNoData = errors.New("no DICOM data is loaded in this ror project yet. Add a folder with DICOM files using the project_add_data tool first")

// openProject returns the working directory and its ror configuration. Errors are
// phrased so that they can be returned to the MCP client as they are.
// If needData is true it is an error if no DICOM data has been imported yet.
func openProject(session *mcp.ServerSession, needData bool) (string, Config, error) {
	dir, err := getInputDir(nil, session)
	if err != nil {
		return "", Config{}, err
	}
	dir_path := filepath.Join(dir, ".ror", "config")
	if _, err := os.Stat(dir_path); os.IsNotExist(err) {
		return "", Config{}, fmt.Errorf("the working directory %s is not a ror project yet (no .ror/config). Use project_init with this path to create the project, or with the path of an existing ror project folder to switch to it", dir)
	}
	config, err := readConfig(dir_path)
	if err != nil {
		return "", Config{}, fmt.Errorf("could not read the ror configuration %s: %v. Make sure that the current user can read the .ror folder", dir_path, err)
	}
	if needData && len(config.Data.DataInfo) == 0 {
		return "", Config{}, errNoData
	}
	return dir, config, nil
}

// errWriteConfig is returned if the .ror/config file could not be updated.
var errWriteConfig = errors.New("could not write the ror configuration (.ror/config). Check that the current user has write permission for the .ror folder of the working directory")

// promptArgs returns the requested prompt arguments and fails if one is missing.
func promptArgs(req *mcp.GetPromptRequest, names ...string) ([]string, error) {
	values := make([]string, len(names))
	for i, name := range names {
		values[i] = strings.TrimSpace(req.Params.Arguments[name])
		if values[i] == "" {
			return nil, fmt.Errorf("prompt %s needs a value for the argument %q", req.Params.Name, name)
		}
	}
	return values, nil
}

func userPrompt(description, text string) *mcp.GetPromptResult {
	return &mcp.GetPromptResult{
		Description: description,
		Messages:    []*mcp.PromptMessage{{Role: "user", Content: &mcp.TextContent{Text: text}}},
	}
}

// needs folder with data and a folder location to work in
func createNewRORDatabase(ctx context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
	a, err := promptArgs(req, "directory", "work_folder")
	if err != nil {
		return nil, err
	}
	directory, work := a[0], a[1]
	return userPrompt("Workflow to create a new ROR working directory and add DICOM image data",
		"Create a new ror project in the work folder '"+work+"' and import the DICOM images from '"+directory+"'.\n\n"+
			"Step by step instructions are:\n\n"+
			"  1. Call the tool project_init with path '"+work+"'. If a new project is created ask the user which project type to use (python, notebook, bash or webapp), use python if they have no preference.\n\n"+
			"  2. Check with server_status if the project already contains data. Only continue if it is empty or the user agrees to add more data.\n\n"+
			"  3. Call the tool project_add_data with path '"+directory+"'. Importing can take several minutes for large folders.\n\n"+
			"  4. Call server_status and report the number of studies and series that were imported."), nil
}

func analyzeDICOMData(ctx context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
	a, err := promptArgs(req, "directory")
	if err != nil {
		return nil, err
	}
	return userPrompt("Workflow to summarize information about a DICOM directory",
		"Summarize information about a folder with DICOM images in '"+a[0]+"'.\n\nStep by step instructions are: \n\n"+
			"  1. Call project_init with the path of a new, empty folder for a temporary ror project (not the data folder itself), then import the data with project_add_data using path '"+a[0]+"'.\n\n"+
			"  2. Show the number of participants, number of DICOM studies and number of DICOM series.\n\n"+
			"  3. Show a list of image modalities and the number of series for each.\n\n"+
			"  4. Show a list of sequence names and the number of studies for each.\n\n"+
			"  5. Show the date range of the studies in the data folder.\n\n"+
			"  6. Show a summary of the StudyDescription DICOM tags.\n\n"+
			"  7. Create up to three examples of image types (like T1, T2, FLAIR) for which the majority of studies have matching image series."), nil
}

func downloadDICOMData(ctx context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
	a, err := promptArgs(req, "directory")
	if err != nil {
		return nil, err
	}
	return userPrompt("Workflow to download test DICOM data using git",
		"Download test DICOM data using git into the directory: "+a[0]+
			"\n\nStep by step instructions are: \n\n"+
			"  1. Create a new directory and change into it with \n"+
			"     'mkdir -p \""+a[0]+"\" && cd \""+a[0]+"\"'\n\n"+
			"  2. Clone the hackathon dataset with\n"+
			"     'git clone https://github.com/ImagingInformatics/hackathon-dataset.git'\n\n"+
			"  3. Enter the new directory and update the submodules to download the DICOM images with\n"+
			"     'cd hackathon-dataset && git submodule update --init --recursive'"), nil
}

func searchDICOMData(ctx context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
	a, err := promptArgs(req, "directory", "criteria")
	if err != nil {
		return nil, err
	}
	return userPrompt("Workflow to search for DICOM data on TCIA",
		"Identify and download TCIA (https://www.cancerimagingarchive.net/access-data/) data for the following criteria: "+a[1]+
			"\n\nStep by step instructions are: \n\n"+
			"  1. Use skill.md online at url: https://raw.githubusercontent.com/kirbyju/tcia-query-skill/refs/heads/main/SKILL.md\n\n"+
			"  2. Use the search functionality to find datasets matching your criteria.\n\n"+
			"  3. Download the relevant DICOM files to the directory: "+a[0]), nil
}

func designSelectStatement(ctx context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
	a, err := promptArgs(req, "directory")
	if err != nil {
		return nil, err
	}
	return userPrompt("Workflow to create a specific select statement",
		"We assume that you want to create a select statement for ror that matches with specific DICOM series or studies in "+a[0]+
			"\n\nInstructions are: \n\n"+readme_md_content), nil
}

var embeddedResources = map[string]string{
	"info":            "This is the 'ror' tool server. 'ror' is a tool to create workflows for the research picture archive and communication systems (PACS).",
	"data":            "", // config.Data.Path,
	"numstudies":      "",
	"numseries":       "",
	"numimages":       "",
	"numparticipants": "",
}

// sessionDirs maps each client connection (*mcp.ServerSession) to the ror project
// folder it works in. project_init switches it. Connections that have not called
// project_init use the server's default working directory (-working_directory).
var sessionDirs sync.Map

// getInputDir returns the working directory of a client connection.
func getInputDir(ctx context.Context, session *mcp.ServerSession) (string, error) {
	if session != nil {
		if dir, ok := sessionDirs.Load(session); ok {
			return dir.(string), nil
		}
	}
	if input_dir != "" {
		return input_dir, nil
	}
	return "", errors.New("no working directory is set for this connection. Use project_init with the path of a project folder")
}

// sessionDir returns the working directory of a client connection or "" if none is set.
func sessionDir(session *mcp.ServerSession) string {
	dir, _ := getInputDir(nil, session)
	return dir
}

func embeddedResource(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	u, err := url.Parse(req.Params.URI)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "embedded" {
		return nil, fmt.Errorf("wrong scheme: %q", u.Scheme)
	}
	key := u.Opaque
	if strings.HasPrefix(key, "tag/") {
		// Parse group/element from URI like embedded:tag/0008/0020
		parts := strings.Split(key, "/")
		if len(parts) == 3 {
			groupStr := parts[1]
			elementStr := parts[2]
			group, err := strconv.ParseUint(groupStr, 16, 16)
			if err != nil {
				return nil, fmt.Errorf("invalid group: %s", groupStr)
			}
			element, err := strconv.ParseUint(elementStr, 16, 16)
			if err != nil {
				return nil, fmt.Errorf("invalid element: %s", elementStr)
			}
			t := tag.Tag{Group: uint16(group), Element: uint16(element)}
			info, err := tag.Find(t)
			if err != nil {
				return nil, fmt.Errorf("tag not found: %v", err)
			}
			return &mcp.ReadResourceResult{
				Contents: []*mcp.ResourceContents{
					{URI: req.Params.URI, MIMEType: "text/plain", Text: info.Keyword},
				},
			}, nil
		} else {
			return nil, fmt.Errorf("invalid tag URI format, expected embedded:tag/group/element")
		}
	} else if strings.HasPrefix(key, "tagname/") {
		// Parse name from URI like embedded:tagname/StudyDate
		parts := strings.Split(key, "/")
		if len(parts) == 2 {
			name := parts[1]
			info, err := tag.FindByName(name)
			if err != nil {
				return nil, fmt.Errorf("tag name not found: %v", err)
			}
			text := fmt.Sprintf("%04x,%04x", info.Tag.Group, info.Tag.Element)
			return &mcp.ReadResourceResult{
				Contents: []*mcp.ResourceContents{
					{URI: req.Params.URI, MIMEType: "text/plain", Text: text},
				},
			}, nil
		} else {
			return nil, fmt.Errorf("invalid tagname URI format, expected embedded:tagname/name")
		}
	} else if strings.HasPrefix(key, "select-grammar") {
		return &mcp.ReadResourceResult{
			Contents: []*mcp.ResourceContents{
				{URI: req.Params.URI, MIMEType: "text/markdown", Text: select_grammar_md_content},
			},
		}, nil
	}
	text, ok := embeddedResources[key]
	if !ok {
		return nil, fmt.Errorf("no embedded resource named %q", key)
	}
	// add the current value for resource "data"
	// our input_dir should be the root folder
	// get the roots - use the first entry
	//res, err := req.Session.ListRoots(ctx, nil)
	//if err != nil {
	//	return nil, fmt.Errorf("listing roots failed: %v", err)
	//}
	//var allroots []string
	//for _, r := range res.Roots {
	//	uri_temp := strings.TrimPrefix(r.URI, "file://")
	//	allroots = append(allroots, uri_temp)
	//}
	input_dir, err := getInputDir(ctx, req.Session)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file: %v", err)
	}

	dir_path := input_dir + "/.ror/config" // should be "./.ror/config"
	config, err := readConfig(dir_path)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file: %v", err)
	}
	if key == "data" {
		// instead of a simple string try to return a json object with the path inside
		var obj = map[string]string{"path": config.Data.Path} // this is relative to the ror directory
		var obj_json []byte
		if obj_json, err = json.MarshalIndent(obj, "", " "); err != nil {
			return nil, fmt.Errorf("failed to marshal json: %v", err)
		}
		return &mcp.ReadResourceResult{
			Contents: []*mcp.ResourceContents{
				{URI: req.Params.URI, MIMEType: "application/json", Text: string(obj_json)},
			},
		}, nil
	}
	if key == "numstudies" {
		text = fmt.Sprintf("%d", len(config.Data.DataInfo))
	}
	if key == "numseries" {
		var datasets = make(map[string]map[string]SeriesInfo)
		datasets = config.Data.DataInfo
		numSeries := 0
		for _, v := range datasets {
			numSeries += len(v)
		}
		text = fmt.Sprintf("%d", numSeries)
	}
	if key == "numimages" {
		var datasets = make(map[string]map[string]SeriesInfo)
		datasets = config.Data.DataInfo
		numImages := 0
		for _, v := range datasets {
			for _, vv := range v {
				numImages += vv.NumImages
			}
		}
		text = fmt.Sprintf("%d", numImages)
	}
	if key == "numparticipants" {
		var datasets = make(map[string]map[string]SeriesInfo)
		datasets = config.Data.DataInfo
		var participants map[string]bool = make(map[string]bool)
		for _, v := range datasets {
			for _, vv := range v {
				participants[patientKey(vv.PatientID, vv.PatientName)] = true
			}
		}
		numParticipants := len(participants)
		text = fmt.Sprintf("%d", numParticipants)
	}

	if text == "" {
		text = "empty string"
	}

	return &mcp.ReadResourceResult{
		Contents: []*mcp.ResourceContents{
			{URI: req.Params.URI, MIMEType: "text/plain", Text: text},
		},
	}, nil
}

// for dataListStudies
type args struct {
	Name string `json:"name,omitempty" jsonschema:"Part of the PatientID or PatientName to filter by. Leave out or use an empty string to list the studies of all patients"`
}

type argsPath struct {
	Path string `json:"path" jsonschema:"the data folder with DICOM images to add"`
}

type argsProjectInit struct {
	Path string `json:"path" jsonschema:"the project folder"`
	Type string `json:"type" jsonschema:"project type: python, notebook, bash, webapp, or repo-url"`
}

type nameUriPair struct {
	Name string `json:"name" jsonschema:"The name of the root"`
	Uri  string `json:"uri" jsonschema:"The uniform resource locator of the root"`
}

type argsListTool struct {
	Roots []nameUriPair `json:"roots,omitempty" jsonschema:"An array of name / uri pairs"`
}

type argsSelect struct {
	Message    string                        `json:"message" jsonschema:"general message if the select statement was found"`
	Select     string                        `json:"select_statement" jsonschema:"the select statement to filter for specific DICOM series"`
	MatchCount int                           `json:"match_count" jsonschema:"the number of matching series or studies for the select statement"`
	Matches    [][]SeriesInstanceUIDWithName `json:"matches,omitempty" jsonschema:"an array with the matching series or studies for the select statement"`
	Complains  []string                      `json:"complains,omitempty" jsonschema:"an array with complains why a series or study could did not match"`
}

type setSelectMessage struct {
	Select string `json:"select" jsonschema:"the select statement to filter in DICOM series"`
}

type argsConfirm struct {
	Confirm bool `json:"confirm" jsonschema:"Set to true to confirm clearing all data"`
}

type serverStatus struct {
	Status   string `json:"status" jsonschema:"the status of the server"`
	Message  string `json:"message" jsonschema:"the message to convey"`
	Version  string `json:"version" jsonschema:"the version of the server"`
	DataPath string `json:"data_path" jsonschema:"the path to the data source"`
	Studies  int    `json:"studies" jsonschema:"the number of studies in the data source"`
	Series   int    `json:"series" jsonschema:"the number of series in the data source"`
}

type result struct {
	Message string `json:"message" jsonschema:"the message to convey"`
}

type resultPatients struct {
	Message           string   `json:"message"`
	Patients          []string `json:"patients,omitempty"`
	TotalRecordsFound int      `json:"total_records_found" jsonschema:"total number of records found"`
	ProcessingTimeMs  int64    `json:"processing_time_ms" jsonschema:"time taken to process the request in milliseconds"`
	DataSourcePath    string   `json:"data_source_path" jsonschema:"path to the data source"`
}

type studyInfo struct {
	PatientID        string `json:"patient_id"`
	PatientName      string `json:"patient_name"`
	StudyDate        string `json:"study_date"`
	StudyDescription string `json:"study_description"`
}

type resultStudies struct {
	Message           string               `json:"message"`
	Studies           map[string]studyInfo `json:"studies,omitempty"`
	TotalRecordsFound int                  `json:"total_records_found" jsonschema:"total number of records found"`
	ProcessingTimeMs  int64                `json:"processing_time_ms" jsonschema:"time taken to process the request in milliseconds"`
	DataSourcePath    string               `json:"data_source_path" jsonschema:"path to the data source"`
}

type seriesOutput struct {
	PatientID         string `json:"patient_id" jsonschema:"the patient ID"`
	PatientName       string `json:"patient_name" jsonschema:"the patient name"`
	StudyDate         string `json:"study_date" jsonschema:"the study date"`
	SeriesNumber      int    `json:"series_number" jsonschema:"the DICOM SeriesNumber (acquisition order within the study)"`
	SeriesDescription string `json:"series_description" jsonschema:"the series description"`
	Modality          string `json:"modality" jsonschema:"the modality"`
	NumberOfImages    int    `json:"number_of_images" jsonschema:"the number of images"`
	SeriesInstanceUID string `json:"series_instance_uid" jsonschema:"the series instance UID"`
	StudyInstanceUID  string `json:"study_instance_uid" jsonschema:"the study instance UID"`
}

type resultSeriesInfo struct {
	Message           string         `json:"message" jsonschema:"the message to convey"`
	Series            []seriesOutput `json:"series,omitempty" jsonschema:"the DICOM series sorted by patient, study date and time, study and SeriesNumber"`
	TotalRecordsFound int            `json:"total_records_found" jsonschema:"total number of records found"`
	Returned          int            `json:"returned"`
	NextCursor        string         `json:"next_cursor,omitempty"`
	ProcessingTimeMs  int64          `json:"processing_time_ms" jsonschema:"time taken to process the request in milliseconds"`
	DataSourcePath    string         `json:"data_source_path" jsonschema:"path to the data source"`
}

type TagInfo struct {
	Group   string `json:"group" jsonschema:"the DICOM tag group in hexadecimal notation (like 0x0008)"`
	Element string `json:"element" jsonschema:"the DICOM tag element in hexadecimal notation (like 0x0020)"`
	Name    string `json:"name,omitempty" jsonschema:"the DICOM keyword of the tag (like StudyDate), empty for private tags"`
	Value   string `json:"value" jsonschema:"the tag value"`
	VR      string `json:"vr" jsonschema:"the kind of value as detected by ror: categorical, numeric, uid, date, ... (not the DICOM VR)"`
}

// if we clear out the data cache we need a result that reports the total numbers
type resultDataCache struct {
	Message           string `json:"message" jsonschema:"the message to convey"`
	NumStudies        int    `json:"numstudies" jsonschema:"the number of DICOM studies"`
	NumSeries         int    `json:"numseries" jsonschema:"the number of DICOM image series"`
	NumImages         int    `json:"numimages" jsonschema:"the number of DICOM images"`
	NumParticipants   int    `json:"numparticipants" jsonschema:"the number of unique PatientID DICOM tags"`
	TotalRecordsFound int    `json:"total_records_found" jsonschema:"total number of records found"`
	ProcessingTimeMs  int64  `json:"processing_time_ms" jsonschema:"time taken to process the request in milliseconds"`
	DataSourcePath    string `json:"data_source_path" jsonschema:"path to the data source"`
}

// TOOL
func projectTool(ctx context.Context, req *mcp.CallToolRequest, args *argsProjectInit) (*mcp.CallToolResult, *result, error) {
	if strings.TrimSpace(args.Path) == "" {
		return nil, nil, errors.New("provide the path of the project folder")
	}
	dir := args.Path
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(input_dir, dir)
	}
	created := false
	if info, err := os.Stat(dir); os.IsNotExist(err) {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return nil, nil, fmt.Errorf("could not create the project folder %s: %v", dir, err)
		}
		created = true
	} else if err != nil {
		return nil, nil, fmt.Errorf("could not access %s: %v", dir, err)
	} else if !info.IsDir() {
		return nil, nil, fmt.Errorf("%s is a file, not a folder", dir)
	}
	// resolve symbolic links so that the same folder always has the same name
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, nil, fmt.Errorf("could not resolve %s: %v", args.Path, err)
	}

	if _, err := os.Stat(filepath.Join(dir, ".ror", "config")); err == nil {
		sessionDirs.Store(req.Session, dir)
		return nil, &result{Message: "Switched this connection to the existing ror project in " + dir + ". Nothing was changed. Use server_status to see the loaded data, or project_add_data to import DICOM data."}, nil
	}

	repo_url := ""
	if args.Type == "repo-url" {
		res, err := req.Session.Elicit(ctx, &mcp.ElicitParams{
			Message: "provide the git repository url to clone",
			RequestedSchema: &jsonschema.Schema{
				Type: "object",
				Properties: map[string]*jsonschema.Schema{
					"repo_url": {Type: "string"},
				},
				Required: []string{"repo_url"},
			},
		})
		if err != nil {
			return nil, nil, fmt.Errorf("project type 'repo-url' needs a git repository url but asking the user for it failed: %v. Use a different project type instead", err)
		}
		url, ok := res.Content["repo_url"].(string)
		if res.Action != "accept" || !ok || url == "" {
			return nil, nil, errors.New("no git repository url was provided, the project was not created")
		}
		repo_url = url
	}
	if err := createTemplateFolders(filepath.Join(dir, ".ror"), args.Type, "LLM User", "", repo_url, ""); err != nil {
		return nil, nil, fmt.Errorf("could not create the ror project in %s: %v", dir, err)
	}
	sessionDirs.Store(req.Session, dir)
	note := ""
	if created {
		note = " (the folder was created)"
	}
	return nil, &result{Message: "Created a new ror project in " + dir + note + ", it is now the current project of this connection. Next, import DICOM data with project_add_data. " +
		"Ignore the .ror/config (zip-)file. Its the ror internal memory and should only be queried or changed by ror. " +
		"To build a workflow change the files entrypoint.sh, stub.py and .ror/virt/Dockerfile to implement your solution. Ensure that generated DICOM images contain stable UIDs, e.g. same uid is generated when run more than once for the same version of your AI. Ensure that you fill or keep DICOM tag 'InstitutionName' (name of your project). Build the docker container using 'docker build -t <image_name> -f .ror/virt/Dockerfile .'. In file 'select.statement' fill in your select statement, the name of your image and tag. Export your build images using 'docker save <image_name> | pigz > <output_file>.tar.gz' and provide this file together with the select.statement file for PACS integration."}, nil
}

// TOOL
func clearOutDataCacheTool(ctx context.Context, req *mcp.CallToolRequest, input *argsConfirm) (*mcp.CallToolResult, *resultDataCache, error) {
	start := time.Now()
	if !input.Confirm {
		return nil, nil, fmt.Errorf("Confirmation required: This action will delete all imported data references from the current ror project. Set 'confirm' to true to proceed.")
	}
	input_dir, config, err := openProject(req.Session, false)
	if err != nil {
		return nil, nil, err
	}

	config.Data.DataInfo = make(map[string]map[string]SeriesInfo)
	config.Data.Path = ""

	// writes back to the project folder the config was read from
	if !config.writeConfig() {
		return nil, nil, errWriteConfig
	}

	elapsed := time.Since(start).Milliseconds()
	// return that we cleared out the data cache, return the current number of dataset as well
	return nil, &resultDataCache{
		Message:           "Removed all data",
		NumStudies:        0,
		NumSeries:         0,
		NumImages:         0,
		TotalRecordsFound: 0,
		ProcessingTimeMs:  elapsed,
		DataSourcePath:    input_dir,
	}, nil
}

var selectComments = regexp.MustCompile("/[*]([^*]|[\r\n]|([*]+([^*/]|[\r\n])))*[*]+/")

// parseSelect parses a SELECT statement (comments are removed first).
// The parser keeps its state in package globals, callers must hold mcpToolMu
// (all tools except project_add_data run with it held, see mcpSafetyMiddleware).
func parseSelect(statement string) (AST, error) {
	InitParser()
	yyDebug = 0
	yyParse(&exprLex{line: []byte(selectComments.ReplaceAllString(statement, " "))})
	if errorOnParse {
		return AST{}, fmt.Errorf("the select statement could not be parsed:\n%s\nRead the resource embedded:select-grammar for the syntax", strings.Join(errorMessages, ""))
	}
	return ast, nil
}

// selectResult evaluates a parsed statement against the loaded data.
func selectResult(a AST, data map[string]map[string]SeriesInfo, message string) *argsSelect {
	matches, complains := findMatchingSets(a, data)
	switch {
	case len(data) == 0:
		message += ". No DICOM data is loaded, use project_add_data to test the statement against data"
	case len(matches) == 0:
		message += ", but no matching datasets found"
	}
	return &argsSelect{
		Message:    message,
		Select:     ast2Select(a),
		MatchCount: len(matches),
		Matches:    matches,
		Complains:  complains,
	}
}

func suggestSelectStatementTool(ctx context.Context, req *mcp.CallToolRequest, input NoInput) (*mcp.CallToolResult, *argsSelect, error) {
	_, config, err := openProject(req.Session, false)
	if err != nil {
		return nil, nil, err
	}
	if len(config.Data.DataInfo) == 0 {
		// without data we can only offer a generic starting point
		return nil, &argsSelect{
			Message: "No data loaded. This is a generic example statement, a better select statement can be suggested after example data was added with project_add_data.",
			Select:  "Select series from study where series named \"volumeA\" has Modality regexp \"(MR|CT|US)\"",
		}, nil
	}
	const seed = "Select series from series where series has Modality containing MR"
	start, err := parseSelect(seed)
	if err != nil {
		return nil, nil, fmt.Errorf("internal error, could not parse the initial statement %q: %v", seed, err)
	}
	// TODO: this uses the old style RuleSet instead of generating a RuleSetL
	improved, _ := start.improveAST(config.Data.DataInfo, func(counter int, total int, bestL2 float64) {
		notifyProgress(ctx, req, float64(counter), float64(total),
			fmt.Sprintf("Progress %d of %d, best L2 currently %f", counter, total, bestL2))
	})
	res := selectResult(improved, config.Data.DataInfo, "Suggested a new select statement (not saved, use set_new_select_statement to keep it)")
	res.Select = strings.Join(humanizeFilter(improved), "\n")
	return nil, res, nil
}

func validateSelectStatementTool(ctx context.Context, req *mcp.CallToolRequest, args *setSelectMessage) (*mcp.CallToolResult, *argsSelect, error) {
	_, config, err := openProject(req.Session, false)
	if err != nil {
		return nil, nil, err
	}
	a, err := parseSelect(args.Select)
	if err != nil {
		// an invalid statement is a valid answer for this tool, report it as a result
		return nil, &argsSelect{Message: "Error, " + err.Error(), MatchCount: 0, Complains: []string{"Error parsing select statement"}}, nil
	}
	return nil, selectResult(a, config.Data.DataInfo, "Success parsing the select statement (not saved)"), nil
}

func setSelectTool(ctx context.Context, req *mcp.CallToolRequest, args *setSelectMessage) (*mcp.CallToolResult, *argsSelect, error) {
	_, config, err := openProject(req.Session, false)
	if err != nil {
		return nil, nil, err
	}
	if strings.TrimSpace(args.Select) == "" {
		return nil, nil, errors.New("the select statement is empty. Provide a statement like: SELECT series FROM study WHERE series has Modality = 'MR'")
	}
	a, err := parseSelect(args.Select)
	if err != nil {
		return nil, nil, fmt.Errorf("%v\nThe current select statement was not changed", err)
	}
	res := selectResult(a, config.Data.DataInfo, "Saved the new select statement")
	config.SeriesFilterType = "select"
	config.SeriesFilter = args.Select
	if !config.writeConfig() {
		return nil, nil, errWriteConfig
	}
	return nil, res, nil
}

var whitespace = regexp.MustCompile(`\s+`)

func showSelectTool(ctx context.Context, req *mcp.CallToolRequest, _ any) (*mcp.CallToolResult, *argsSelect, error) {
	_, config, err := openProject(req.Session, false)
	if err != nil {
		return nil, nil, err
	}
	if strings.TrimSpace(config.SeriesFilter) == "" || config.SeriesFilterType != "select" {
		return nil, &argsSelect{Message: fmt.Sprintf("No select statement has been set yet (current filter is %q of type %q). Use suggest_select_statement or set_new_select_statement to create one", config.SeriesFilter, config.SeriesFilterType)}, nil
	}
	a, err := parseSelect(config.SeriesFilter)
	if err != nil {
		return nil, nil, fmt.Errorf("the stored select statement %q is not valid: %v. Use set_new_select_statement to replace it", config.SeriesFilter, err)
	}
	res := selectResult(a, config.Data.DataInfo, "Current select statement")
	res.Select = whitespace.ReplaceAllString(strings.ReplaceAll(res.Select, "\n", ""), " ")
	return nil, res, nil
}

func dataListPatients(ctx context.Context, req *mcp.CallToolRequest, _ any) (*mcp.CallToolResult, *resultPatients, error) {
	start := time.Now()
	input_dir, config, err := openProject(req.Session, true)
	if err != nil {
		return nil, nil, err
	}

	// one entry per patient (patientKey), shown as patientLabel
	participantsMap := make(map[string]string)
	for _, element := range config.Data.DataInfo {
		for _, element2 := range element {
			participantsMap[patientKey(element2.PatientID, element2.PatientName)] = patientLabel(element2.PatientID, element2.PatientName)
		}
	}
	participants := make([]string, 0, len(participantsMap))
	for _, label := range participantsMap {
		participants = append(participants, label)
	}
	sort.Strings(participants)
	elapsed := time.Since(start).Milliseconds()
	return nil, &resultPatients{
		Message:           "List of patients in " + config.Data.Path + ". Each entry is the PatientID, followed by '-' and the PatientName if the name is set and differs from the id. Use an entry (or a part of it) as 'name' in get_study_info to list the studies of that patient.",
		Patients:          participants,
		TotalRecordsFound: len(participants),
		ProcessingTimeMs:  elapsed,
		DataSourcePath:    input_dir,
	}, nil
}

// name could be a part of a patient name.
func dataListStudies(ctx context.Context, req *mcp.CallToolRequest, args *args) (*mcp.CallToolResult, *resultStudies, error) {
	start := time.Now()
	input_dir, config, err := openProject(req.Session, true)
	if err != nil {
		return nil, nil, err
	}
	var studyAndDate map[string]studyInfo = make(map[string]studyInfo, 0)
	for key, element := range config.Data.DataInfo { // study
		for _, element2 := range element { // series
			name := patientLabel(element2.PatientID, element2.PatientName)

			studyDate := ""
			for _, a := range element2.All {
				t := tag.StudyDate
				if a.Tag == t {
					studyDate = strings.Join(a.Value, ",")
					layout := "20060102"
					t, err := time.Parse(layout, studyDate)
					if err == nil {
						studyDate = t.Format("2006/01/02")
					}
					break
				}
			}
			// user may provide the name of a patient to filter the results
			if args.Name != "" {
				if !strings.Contains(name, args.Name) {
					continue
				}
			}
			studyAndDate[key] = studyInfo{
				PatientID:        element2.PatientID,
				PatientName:      element2.PatientName,
				StudyDate:        studyDate,
				StudyDescription: element2.StudyDescription,
			}
			// we can break here because we already found a study that matches, no sense in iterating more over series in that study
			break
			// data += fmt.Sprintf("Patient: %s, Study %s (Date: %s) Series %s: %d images\n", name, key, studyDate, key2, element2.NumImages)
		}

	}
	elapsed := time.Since(start).Milliseconds()

	if len(studyAndDate) == 0 && args.Name != "" {
		return nil, &resultStudies{
			Message:           "No studies found for the specified patient name (or patient id).",
			Studies:           studyAndDate,
			TotalRecordsFound: len(studyAndDate),
			ProcessingTimeMs:  elapsed,
			DataSourcePath:    input_dir,
		}, nil
	}

	return nil, &resultStudies{
		Message:           "Mapping of StudyInstanceUIDs and their associated PatientID, PatientName, StudyDate and StudyDescription from data path " + config.Data.Path,
		Studies:           studyAndDate,
		TotalRecordsFound: len(studyAndDate),
		ProcessingTimeMs:  elapsed,
		DataSourcePath:    input_dir,
	}, nil
}

type argsSeries struct {
	StudyInstanceUIDs []string `json:"study_instance_uids,omitempty" jsonschema:"List of StudyInstanceUIDs for the studies to query. If empty, returns series for all studies."`
	Limit             int      `json:"limit,omitempty"`
	Cursor            string   `json:"cursor,omitempty"`
}

// paging limits: series are small records, tag lists are about 10 KB per series
const (
	seriesPageDefault = 100
	seriesPageMax     = 1000
	tagsPageDefault   = 10
	tagsPageMax       = 50
)

// pageBounds returns the range [start, end) of the page selected by cursor and limit
// in a list with total entries, and the cursor of the following page ("" on the last page).
// Cursors are opaque to clients, they encode the offset of the first entry.
func pageBounds(cursor string, limit, defaultLimit, maxLimit, total int) (int, int, string, error) {
	if limit <= 0 {
		limit = defaultLimit
	}
	if limit > maxLimit {
		limit = maxLimit
	}
	start := 0
	if cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		if err == nil {
			start, err = strconv.Atoi(strings.TrimPrefix(string(raw), "offset:"))
		}
		if err != nil || !strings.HasPrefix(string(raw), "offset:") || start < 0 || start > total {
			return 0, 0, "", fmt.Errorf("invalid cursor %q. Use the next_cursor value of the previous response, or leave cursor out to start at the first page", cursor)
		}
	}
	end := start + limit
	if end >= total {
		return start, total, "", nil
	}
	return start, end, base64.RawURLEncoding.EncodeToString([]byte("offset:" + strconv.Itoa(end))), nil
}

// pageMessage describes which part of a paged list a response contains.
func pageMessage(what string, start, end, total int, next string) string {
	if next == "" && start == 0 {
		return fmt.Sprintf("All %d %s.", total, what)
	}
	msg := fmt.Sprintf("%s %d to %d of %d.", what, start+1, end, total)
	if next != "" {
		msg += " Call again with cursor set to next_cursor for the next page."
	}
	return msg
}

// tagValue returns the value of a DICOM tag stored for a series, or "".
func tagValue(series SeriesInfo, t tag.Tag) string {
	for _, a := range series.All {
		if a.Tag == t {
			return strings.Join(a.Value, ",")
		}
	}
	return ""
}

func studyDateOf(series SeriesInfo) string {
	for _, a := range series.All {
		if a.Tag == tag.StudyDate {
			studyDate := strings.Join(a.Value, ",")
			if t, err := time.Parse("20060102", studyDate); err == nil {
				return t.Format("2006/01/02")
			}
			return studyDate
		}
	}
	return ""
}

func dataListSeries(ctx context.Context, req *mcp.CallToolRequest, args *argsSeries) (*mcp.CallToolResult, *resultSeriesInfo, error) {
	start := time.Now()
	input_dir, config, err := openProject(req.Session, true)
	if err != nil {
		return nil, nil, err
	}

	// Create a map of requested study UIDs for fast lookup
	requestMap := make(map[string]bool)
	for _, uid := range args.StudyInstanceUIDs {
		requestMap[uid] = true
	}

	// Collect the matching series and sort them the way a reader browses the data:
	// by patient, the patient's studies in time order, and the series of a study in
	// acquisition order (SeriesNumber). The UIDs only break ties so that the order,
	// and with it the paging, is deterministic.
	type ref struct {
		study, series, patient, studyDateTime string
		seriesNumber                          int
	}
	refs := make([]ref, 0)
	for study, element := range config.Data.DataInfo {
		if len(requestMap) > 0 && !requestMap[study] {
			continue
		}
		for series, info := range element {
			refs = append(refs, ref{
				study:         study,
				series:        series,
				patient:       patientLabel(info.PatientID, info.PatientName),
				studyDateTime: tagValue(info, tag.StudyDate) + tagValue(info, tag.StudyTime), // YYYYMMDDHHMMSS sorts as text
				seriesNumber:  info.SeriesNumber,
			})
		}
	}
	sort.Slice(refs, func(i, j int) bool {
		a, b := refs[i], refs[j]
		switch {
		case a.patient != b.patient:
			return a.patient < b.patient
		case a.studyDateTime != b.studyDateTime:
			return a.studyDateTime < b.studyDateTime
		case a.study != b.study:
			return a.study < b.study
		case a.seriesNumber != b.seriesNumber:
			return a.seriesNumber < b.seriesNumber
		}
		return a.series < b.series
	})

	from, to, next, err := pageBounds(args.Cursor, args.Limit, seriesPageDefault, seriesPageMax, len(refs))
	if err != nil {
		return nil, nil, err
	}
	series := make([]seriesOutput, 0, to-from)
	for _, r := range refs[from:to] {
		element2 := config.Data.DataInfo[r.study][r.series]
		series = append(series, seriesOutput{
			PatientID:         element2.PatientID,
			PatientName:       element2.PatientName,
			StudyDate:         studyDateOf(element2),
			SeriesNumber:      element2.SeriesNumber,
			SeriesDescription: element2.SeriesDescription,
			Modality:          element2.Modality,
			NumberOfImages:    element2.NumImages,
			StudyInstanceUID:  r.study,
			SeriesInstanceUID: r.series,
		})
	}
	elapsed := time.Since(start).Milliseconds()
	return nil, &resultSeriesInfo{
		Message:           pageMessage("series", from, to, len(refs), next) + " Data path: " + config.Data.Path,
		Series:            series,
		TotalRecordsFound: len(refs),
		Returned:          len(series),
		NextCursor:        next,
		ProcessingTimeMs:  elapsed,
		DataSourcePath:    input_dir,
	}, nil
}

type argsTagsList struct {
	SeriesInstanceUIDs []string `json:"series_instance_uids" jsonschema:"list of series instance UIDs to get tags for"`
	Subset             string   `json:"subset,omitempty" jsonschema:"subset of tags to return: 'all', 'patient level', 'study level', 'scanner', or 'scan parameter'"`
	Limit              int      `json:"limit,omitempty"`
	Cursor             string   `json:"cursor,omitempty"`
}

type TagsBySeriesUID struct {
	SeriesInstanceUID string    `json:"series_instance_uid" jsonschema:"the series instance UID"`
	Tags              []TagInfo `json:"tags" jsonschema:"array of DICOM tags for this series"`
}

type resultTagsBySeriesUID struct {
	Message           string            `json:"message" jsonschema:"the message to convey"`
	Data              []TagsBySeriesUID `json:"data,omitempty" jsonschema:"tags grouped by series instance UID"`
	NotFound          []string          `json:"not_found,omitempty"`
	TotalRecordsFound int               `json:"total_records_found" jsonschema:"total number of records found"`
	Returned          int               `json:"returned"`
	NextCursor        string            `json:"next_cursor,omitempty"`
	ProcessingTimeMs  int64             `json:"processing_time_ms" jsonschema:"time taken to process the request in milliseconds"`
	DataSourcePath    string            `json:"data_source_path" jsonschema:"path to the data source"`
}

// Predefined DICOM tag lists for different categories
var patientLevelTags = map[string]bool{
	"0x00100010": true, // PatientName
	"0x00100020": true, // PatientID
	"0x00100030": true, // PatientBirthDate
	"0x00100040": true, // PatientSex
	"0x00101000": true, // OtherPatientIDs
	"0x00101001": true, // OtherPatientNames
}

var studyLevelTags = map[string]bool{
	"0x00080020": true, // StudyDate
	"0x00080030": true, // StudyTime
	"0x0008103e": true, // SeriesDescription
	"0x00081030": true, // StudyDescription
	"0x0008103f": true, // SeriesComments
	"0x00080050": true, // AccessionNumber
	"0x00080090": true, // ReferringPhysicianName
	"0x00081110": true, // ReferencedStudySequence
	"0x00200010": true, // StudyID
}

var scannerTags = map[string]bool{
	"0x00080070": true, // Manufacturer
	"0x00080080": true, // InstitutionName
	"0x00181000": true, // DeviceSerialNumber
	"0x00081040": true, // InstitutionalDepartmentName
	"0x00081090": true, // ManufacturersModelName
	"0x00181010": true, // SecondsAcquisitionTime
	"0x00181020": true, // SoftwareVersions
	"0x00181030": true, // ProtocolName
	"0x00181040": true, // ContrastBolusAgent
	"0x00181041": true, // ContrastBolusAgentSequence
	"0x00181050": true, // SliceThickness
	"0x00181060": true, // TriggerTime
	"0x00181065": true, // FrameTimeVector
	"0x00181070": true, // GantryDetectorTilt
	"0x00181090": true, // DataCollectionDiameter
}

var scanParameterTags = map[string]bool{
	"0x00180015": true, // BodyPartExamined
	"0x00180020": true, // ScanningSequence
	"0x00180021": true, // SequenceVariant
	"0x00180022": true, // ScanOptions
	"0x00180023": true, // MRAcquisitionType
	"0x00180024": true, // SeriesNumber
	"0x00180025": true, // AcquisitionNumber
	"0x00180050": true, // SliceThickness
	"0x00180060": true, // KVP
	"0x00180080": true, // RepetitionTime
	"0x00180081": true, // EchoTime
	"0x00180082": true, // InversionTime
	"0x00180083": true, // NumberOfAverages
	"0x00180084": true, // ImagingFrequency
	"0x00180085": true, // ImagedNucleus
	"0x00180086": true, // EchoTrainLength
	"0x00180087": true, // MagneticFieldStrength
	"0x00180088": true, // SpacingBetweenSlices
	"0x00180089": true, // NumberOfPhaseEncodingSteps
	"0x0018008a": true, // DataCollectionDiameter
	"0x0018008b": true, // FlipAngle
	"0x00180091": true, // EchoTrainLength
	"0x00180093": true, // PercentSampling
	"0x00180094": true, // PercentPhaseFieldOfView
	"0x00181210": true, // ConvolutionKernel
	"0x00181074": true, // RadionuclideTotalDose
}

func shouldIncludeTag(tagStr string, subset string) bool {
	if subset == "all" {
		return true
	}
	switch subset {
	case "patient level":
		return patientLevelTags[tagStr]
	case "study level":
		return studyLevelTags[tagStr]
	case "scanner":
		return scannerTags[tagStr]
	case "scan parameter":
		return scanParameterTags[tagStr]
	default:
		return true
	}
}

func dataListTags(ctx context.Context, req *mcp.CallToolRequest, args *argsTagsList) (*mcp.CallToolResult, *resultTagsBySeriesUID, error) {
	start := time.Now()
	input_dir, config, err := openProject(req.Session, true)
	if err != nil {
		return nil, nil, err
	}

	if len(args.SeriesInstanceUIDs) == 0 {
		return nil, nil, errors.New("provide at least one SeriesInstanceUID in series_instance_uids. Use get_series_info to list the available series")
	}

	// where is each series stored (a SeriesInstanceUID could appear in more than one study)
	studiesOf := make(map[string][]string)
	for study, element := range config.Data.DataInfo {
		for series := range element {
			studiesOf[series] = append(studiesOf[series], study)
		}
	}
	// the requested series in request order, without duplicates
	type ref struct{ study, series string }
	refs := make([]ref, 0)
	notFound := make([]string, 0)
	seen := make(map[string]bool)
	for _, uid := range args.SeriesInstanceUIDs {
		if seen[uid] {
			continue
		}
		seen[uid] = true
		studies := studiesOf[uid]
		if len(studies) == 0 {
			notFound = append(notFound, uid)
			continue
		}
		sort.Strings(studies)
		for _, study := range studies {
			refs = append(refs, ref{study, uid})
		}
	}
	if len(refs) == 0 {
		return nil, nil, errors.New("none of the requested series instance UIDs were found in the loaded data. Make sure you provide SeriesInstanceUIDs, not StudyInstanceUIDs. Use get_series_info to list the available series")
	}

	from, to, next, err := pageBounds(args.Cursor, args.Limit, tagsPageDefault, tagsPageMax, len(refs))
	if err != nil {
		return nil, nil, err
	}
	resultData := make([]TagsBySeriesUID, 0, to-from)
	for _, r := range refs[from:to] {
		tags := make([]TagInfo, 0)
		for _, a := range config.Data.DataInfo[r.study][r.series].All {
			tagStr := fmt.Sprintf("%#04x%04x", a.Tag.Group, a.Tag.Element)
			// Check if this tag should be included based on subset filter
			if !shouldIncludeTag(tagStr, args.Subset) {
				continue
			}
			name := ""
			if info, err := tag.Find(a.Tag); err == nil {
				name = info.Keyword
			}
			tags = append(tags, TagInfo{
				Group:   fmt.Sprintf("%#04x", a.Tag.Group),
				Element: fmt.Sprintf("%#04x", a.Tag.Element),
				Name:    name,
				Value:   strings.Join(a.Value, ","),
				VR:      a.Type,
			})
		}
		resultData = append(resultData, TagsBySeriesUID{SeriesInstanceUID: r.series, Tags: tags})
	}

	msg := pageMessage("series", from, to, len(refs), next) + " Each series contains tags with group, element, name, value type and value. Data path: " + config.Data.Path
	if len(notFound) > 0 {
		msg += fmt.Sprintf(". %d requested series were not found (see not_found)", len(notFound))
	}
	elapsed := time.Since(start).Milliseconds()
	return nil, &resultTagsBySeriesUID{
		Message:           msg,
		Data:              resultData,
		NotFound:          notFound,
		TotalRecordsFound: len(refs),
		Returned:          len(resultData),
		NextCursor:        next,
		ProcessingTimeMs:  elapsed,
		DataSourcePath:    input_dir,
	}, nil
}

func addDataCacheTool(ctx context.Context, req *mcp.CallToolRequest, args *argsPath) (*mcp.CallToolResult, *resultDataCache, error) {
	start := time.Now()
	input_dir, config, err := openProject(req.Session, false)
	if err != nil {
		return nil, nil, err
	}

	// The following will take a while... should we report back of our progress?
	var tmp_data_path string = string(args.Path)
	// Check if the path exists and is a directory
	if info, err := os.Stat(tmp_data_path); err != nil || !info.IsDir() {
		return nil, nil, fmt.Errorf("the data path %q does not exist or is not a directory", args.Path)
	}
	// change the config value only if the above worked
	config.Data.Path = tmp_data_path

	studies, err := dataSets(config, config.Data.DataInfo, func(counter int, nonDICOM int, numStudies int, numSeries int) {
		notifyProgress(ctx, req, float64(counter), 0,
			fmt.Sprintf("Imported %d files (%d non-DICOM skipped, %d studies, %d series)", counter, nonDICOM, numStudies, numSeries))
	})
	if err != nil {
		return nil, nil, fmt.Errorf("importing DICOM data from %s failed: %w", args.Path, err)
	}
	if app != nil {
		app.Stop()
	}

	if len(studies) == 0 {
		return nil, nil, fmt.Errorf("no DICOM files were found in %s. Check the path and uncompress any zip archives first", args.Path)
	}

	// update the config file now - the above dataSets can take a long time and other
	// tools may have changed the config in the meantime (this tool runs without mcpToolMu).
	mcpToolMu.Lock()
	config, err = readConfig(filepath.Join(input_dir, ".ror", "config"))
	if err != nil {
		mcpToolMu.Unlock()
		return nil, nil, fmt.Errorf("could not re-read the ror configuration after importing: %v", err)
	}
	// TODO: should this add/merge to the existing DataInfo? What if we call the add/data tool multiple times with different data paths?
	config.Data.DataInfo = studies
	config.Data.Path = args.Path
	ok := config.writeConfig()
	mcpToolMu.Unlock()
	if !ok {
		return nil, nil, errWriteConfig
	}
	numSeries := 0
	for _, v := range studies {
		numSeries += len(v)
	}
	numImages := 0
	for _, v := range studies {
		for _, vv := range v {
			numImages += vv.NumImages
		}
	}
	var participants map[string]bool = make(map[string]bool)
	for _, v := range studies {
		for _, vv := range v {
			participants[patientKey(vv.PatientID, vv.PatientName)] = true
		}
	}
	numParticipants := len(participants)

	elapsed := time.Since(start).Milliseconds()
	// return that we cleared out the data cache, return the current number of dataset as well
	return nil, &resultDataCache{
		Message:           "Added the data path " + config.Data.Path,
		NumStudies:        len(studies),
		NumSeries:         numSeries,
		NumImages:         numImages,
		NumParticipants:   numParticipants,
		TotalRecordsFound: len(studies),
		ProcessingTimeMs:  elapsed,
		DataSourcePath:    input_dir,
	}, nil
}

func rootsListTool(ctx context.Context, req *mcp.CallToolRequest, _ NoInput) (*mcp.CallToolResult, *argsListTool, error) {
	dir, err := getInputDir(ctx, req.Session)
	if err != nil {
		return nil, nil, err
	}
	return nil, &argsListTool{
		Roots: []nameUriPair{{Name: "CurrentProjectFolder", Uri: "file://" + dir}},
	}, nil
}

// complete offers directory completions for prompt arguments that take a folder.
func complete(ctx context.Context, req *mcp.CompleteRequest) (*mcp.CompleteResult, error) {
	values := []string{}
	if req.Params.Ref != nil && req.Params.Ref.Type == "ref/prompt" {
		switch req.Params.Argument.Name {
		case "directory", "work_folder":
			values = completeDirectory(req.Params.Argument.Value, sessionDir(req.Session))
		}
	}
	const maxValues = 100 // limit of the MCP specification
	hasMore := len(values) > maxValues
	if hasMore {
		values = values[:maxValues]
	}
	return &mcp.CompleteResult{
		Completion: mcp.CompletionResultDetails{Values: values, Total: len(values), HasMore: hasMore},
	}, nil
}

// completeDirectory lists the directories that start with prefix.
func completeDirectory(prefix string, base_dir string) []string {
	dir, base := filepath.Split(prefix)
	readDir := dir
	if readDir == "" {
		readDir = base_dir
	}
	entries, err := os.ReadDir(readDir)
	if err != nil {
		return []string{}
	}
	values := []string{}
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || !strings.HasPrefix(name, base) || (strings.HasPrefix(name, ".") && !strings.HasPrefix(base, ".")) {
			continue
		}
		values = append(values, dir+name+string(filepath.Separator))
	}
	return values
}
