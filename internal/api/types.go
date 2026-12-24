package api

import "encoding/json"

type StartSessionRequest struct {
	BaseImage   string               `json:"base_image"`
	Egress      *EgressConfigRequest `json:"egress"`
	Environment map[string]string    `json:"environment"`
	MemoryBytes *int64               `json:"memory_bytes"`
	Cpus        *float64             `json:"cpus"`
	Docker      bool                 `json:"docker"`
}

type StartSessionResponse struct {
	SessionID string `json:"session_id"`
}

type SeedSessionResponse struct {
	Seeded []string `json:"seeded"`
}

type RunRequest struct {
	Commands []string `json:"commands"`
	FailFast bool     `json:"fail_fast"`
	Timeout  *int     `json:"timeout"`
}

type RunResult struct {
	Command  string `json:"command"`
	Output   string `json:"output"`
	ExitCode int    `json:"exit_code"`
	TimedOut bool   `json:"timed_out"`
}

type RunResponse struct {
	Results []RunResult `json:"results"`
}

type ErrorMessage struct {
	Detail string `json:"detail"`
}

type FsErrorCode string

const (
	FsInvalidPath         FsErrorCode = "invalid_path"
	FsNotFound            FsErrorCode = "not_found"
	FsNotADirectory       FsErrorCode = "not_a_directory"
	FsIsADirectory        FsErrorCode = "is_a_directory"
	FsNotATextFile        FsErrorCode = "not_a_text_file"
	FsStringNotFound      FsErrorCode = "string_not_found"
	FsMultipleOccurrences FsErrorCode = "multiple_occurrences"
	FsAlreadyExists       FsErrorCode = "already_exists"
	FsTooLarge            FsErrorCode = "too_large"
	FsInvalidOffset       FsErrorCode = "invalid_offset"
	FsPermissionDenied    FsErrorCode = "permission_denied"
	FsExecFailed          FsErrorCode = "exec_failed"
	FsInvalidPattern      FsErrorCode = "invalid_pattern"
)

type FsError struct {
	Code    FsErrorCode `json:"code"`
	Message string      `json:"message"`
}

type FsEntry struct {
	Path  string `json:"path"`
	IsDir bool   `json:"is_dir"`
}

type FsLsRequest struct {
	Path string `json:"path"`
}

type FsLsResponse struct {
	Entries []FsEntry `json:"entries"`
	Error   *FsError  `json:"error"`
}

type FsReadRequest struct {
	Path   string `json:"path"`
	Offset int    `json:"offset"`
	Limit  int    `json:"limit"`
}

type FsReadResponse struct {
	Content    *string  `json:"content"`
	Encoding   *string  `json:"encoding"`
	TotalLines *int     `json:"total_lines"`
	EndLine    *int     `json:"end_line"`
	Truncated  bool     `json:"truncated"`
	Error      *FsError `json:"error"`
}

type FsGrepRequest struct {
	Pattern string   `json:"pattern"`
	Path    string   `json:"path"`
	Glob    *string  `json:"glob"`
	Exclude []string `json:"exclude"`
}

type FsGrepMatch struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Text string `json:"text"`
}

type FsGrepResponse struct {
	Matches   []FsGrepMatch `json:"matches"`
	Truncated bool          `json:"truncated"`
	Error     *FsError      `json:"error"`
}

type FsGlobRequest struct {
	Pattern string   `json:"pattern"`
	Path    string   `json:"path"`
	Exclude []string `json:"exclude"`
}

type FsGlobResponse struct {
	Matches []FsEntry `json:"matches"`
	Error   *FsError  `json:"error"`
}

type FsWriteRequest struct {
	Path    string `json:"path"`
	Content []byte `json:"content"`
	Mode    int    `json:"mode"`
}

type FsWriteResponse struct {
	Error *FsError `json:"error"`
}

func (r FsWriteResponse) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Error *FsError `json:"error"`
		OK    bool     `json:"ok"`
	}{r.Error, r.Error == nil})
}

type FsEditRequest struct {
	Path       string `json:"path"`
	Old        string `json:"old"`
	New        string `json:"new"`
	ReplaceAll bool   `json:"replace_all"`
}

type FsEditResponse struct {
	Occurrences *int     `json:"occurrences"`
	Error       *FsError `json:"error"`
}

type FsDeleteRequest struct {
	Path string `json:"path"`
}

type FsDeleteResponse struct {
	Removed bool     `json:"removed"`
	Error   *FsError `json:"error"`
}

func (r FsDeleteResponse) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Removed bool     `json:"removed"`
		Error   *FsError `json:"error"`
		OK      bool     `json:"ok"`
	}{r.Removed, r.Error, r.Error == nil})
}

type ExecStartRequest struct {
	Command string `json:"command"`
	Timeout *int   `json:"timeout"`
}

type ExecStartResponse struct {
	ExecID string `json:"exec_id"`
}

type ExecStatus struct {
	ExecID   string `json:"exec_id"`
	State    string `json:"state"`
	Output   string `json:"output"`
	ExitCode *int   `json:"exit_code"`
	TimedOut bool   `json:"timed_out"`
}

type NodeStatus struct {
	Node       string `json:"node"`
	Sessions   int    `json:"sessions"`
	Goroutines int    `json:"goroutines"`
	RSSBytes   int64  `json:"rss_bytes"`
	Draining   bool   `json:"draining"`
	Runtime    string `json:"runtime"`

	Clocksource  string `json:"clocksource"`
	ClockWarning string `json:"clock_warning,omitempty"`
}

type Capabilities struct {
	Browser bool `json:"browser"`
	Docker  bool `json:"docker"`
}

type BrowserStartRequest struct {
	MemoryBytes     int64   `json:"memory_bytes"`
	Cpus            float64 `json:"cpus"`
	ExtensionSHA256 string  `json:"extension_sha256"`
}

type BrowserStartResponse struct {
	Started       bool     `json:"started"`
	Profile       string   `json:"profile"`
	RestoredURLs  []string `json:"restored_urls"`
	DevtoolsPort  int      `json:"devtools_port"`
	BrowserWSPath string   `json:"browser_ws_path"`
}

func (r BrowserStartResponse) MarshalJSON() ([]byte, error) {
	type plain BrowserStartResponse
	r.RestoredURLs = nonNil(r.RestoredURLs)
	return json.Marshal(plain(r))
}

type BrowserStopResponse struct {
	SavedURLs []string `json:"saved_urls"`
	OOMKilled bool     `json:"oom_killed"`
}

func (r BrowserStopResponse) MarshalJSON() ([]byte, error) {
	type plain BrowserStopResponse
	r.SavedURLs = nonNil(r.SavedURLs)
	return json.Marshal(plain(r))
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// AnnouncePath is the router endpoint nodes POST their NodeAnnouncement to.
const AnnouncePath = "/-/nodes/announce"

// NodeAnnouncement is what a node POSTs to every router's /-/nodes/announce.
type NodeAnnouncement struct {
	Name         string `json:"name"`
	URL          string `json:"url"`
	Sessions     int    `json:"sessions"`
	Version      string `json:"version"`
	Draining     bool   `json:"draining"`
	Docker       bool   `json:"docker,omitempty"`
	ClockWarning string `json:"clock_warning,omitempty"`
}
