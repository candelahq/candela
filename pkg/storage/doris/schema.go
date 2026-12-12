package doris

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/candelahq/candela/pkg/storage"
)

const dorisTimeFormat = "2006-01-02 15:04:05.000000"

var identPartRe = regexp.MustCompile(`^[a-zA-Z0-9_]+$`)

// sanitizeTableRef validates a dotted identifier (e.g., "candela.llm_spans" or
// "internal.candela.llm_spans") and returns a backtick-quoted SQL identifier.
func sanitizeTableRef(database, table string) (string, error) {
	if database == "" {
		database = "candela"
	}
	if table == "" {
		table = "llm_spans"
	}
	parts := append(strings.Split(database, "."), table)
	quoted := make([]string, len(parts))
	for i, p := range parts {
		if !identPartRe.MatchString(p) {
			return "", fmt.Errorf("doris: invalid SQL identifier segment %q", p)
		}
		quoted[i] = "`" + p + "`"
	}
	return strings.Join(quoted, "."), nil
}

// streamLoadDBName strips an optional catalog prefix (e.g. "internal.candela" -> "candela")
// for Doris FE HTTP Stream Load URLs (/api/{db}/{table}/_stream_load).
func streamLoadDBName(database string) (string, error) {
	if database == "" {
		return "candela", nil
	}
	parts := strings.Split(database, ".")
	db := parts[len(parts)-1]
	if !identPartRe.MatchString(db) {
		return "", fmt.Errorf("doris: invalid database name %q", database)
	}
	return db, nil
}

// phiAttributeKeys are stripped from attributes/labels before serializing to Doris
// to guarantee Zero-PHI storage in the OLAP tier.
var phiAttributeKeys = map[string]bool{
	"gen_ai.prompt":          true,
	"gen_ai.completion":      true,
	"gen_ai.input.messages":  true,
	"gen_ai.output.messages": true,
	"gen_ai.reasoning":       true,
	"gen_ai.content":         true,
	"input":                  true,
	"output":                 true,
	"prompt":                 true,
	"completion":             true,
	"input_content":          true,
	"output_content":         true,
	"reasoning_content":      true,
}

func isDorisPHIKey(k string) bool {
	lk := strings.ToLower(strings.TrimSpace(k))
	if phiAttributeKeys[lk] {
		return true
	}
	for _, prefix := range []string{
		"gen_ai.prompt.",
		"gen_ai.prompt_",
		"gen_ai.completion.",
		"gen_ai.completion_",
		"input.",
		"output.",
		"prompt.",
		"prompt_",
		"completion.",
		"completion_",
	} {
		if strings.HasPrefix(lk, prefix) {
			return true
		}
	}
	return false
}

func scrubMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		if isDorisPHIKey(k) {
			continue
		}
		out[k] = v
	}
	return out
}

func formatKindString(k storage.SpanKind) string {
	switch k {
	case storage.SpanKindLLM:
		return "LLM"
	case storage.SpanKindAgent:
		return "AGENT"
	case storage.SpanKindTool:
		return "TOOL"
	case storage.SpanKindRetrieval:
		return "RETRIEVAL"
	case storage.SpanKindEmbedding:
		return "EMBEDDING"
	case storage.SpanKindChain:
		return "CHAIN"
	case storage.SpanKindGeneral:
		return "GENERAL"
	default:
		return "UNSPECIFIED"
	}
}

func formatStatusString(s storage.SpanStatus) string {
	switch s {
	case storage.SpanStatusOK:
		return "OK"
	case storage.SpanStatusError:
		return "ERROR"
	default:
		return "UNSET"
	}
}

func parseStatusString(s string) storage.SpanStatus {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "OK", "1":
		return storage.SpanStatusOK
	case "ERROR", "2":
		return storage.SpanStatusError
	default:
		return storage.SpanStatusUnspecified
	}
}

func parseKindValue(raw string) storage.SpanKind {
	s := strings.ToUpper(strings.TrimSpace(raw))
	switch s {
	case "1", "LLM", "SPAN_KIND_LLM":
		return storage.SpanKindLLM
	case "2", "AGENT", "SPAN_KIND_AGENT":
		return storage.SpanKindAgent
	case "3", "TOOL", "SPAN_KIND_TOOL":
		return storage.SpanKindTool
	case "4", "RETRIEVAL", "SPAN_KIND_RETRIEVAL":
		return storage.SpanKindRetrieval
	case "5", "EMBEDDING", "SPAN_KIND_EMBEDDING":
		return storage.SpanKindEmbedding
	case "6", "CHAIN", "SPAN_KIND_CHAIN":
		return storage.SpanKindChain
	case "7", "GENERAL", "SPAN_KIND_GENERAL":
		return storage.SpanKindGeneral
	default:
		return storage.SpanKindUnspecified
	}
}

// dorisSpanRow represents the canonical internal.candela.llm_spans JSON row
// for Doris Stream Load. It intentionally contains ZERO prompt/completion/reasoning fields.
type dorisSpanRow struct {
	StartTime           string            `json:"start_time"`
	SpanID              string            `json:"span_id"`
	TraceID             string            `json:"trace_id"`
	ParentSpanID        string            `json:"parent_span_id"`
	Name                string            `json:"name"`
	Kind                string            `json:"kind"`
	Status              string            `json:"status"`
	StatusMessage       string            `json:"status_message"`
	EndTime             string            `json:"end_time"`
	DurationMs          int64             `json:"duration_ms"`
	ProjectID           string            `json:"project_id"`
	Environment         string            `json:"environment"`
	ServiceName         string            `json:"service_name"`
	UserID              string            `json:"user_id"`
	SessionID           string            `json:"session_id"`
	TenantID            string            `json:"tenant_id"`
	TaskID              string            `json:"task_id"`
	JobID               string            `json:"job_id"`
	TraceGroup          string            `json:"trace_group"`
	Model               string            `json:"model"`
	Provider            string            `json:"provider"`
	InputTokens         int64             `json:"input_tokens"`
	OutputTokens        int64             `json:"output_tokens"`
	TotalTokens         int64             `json:"total_tokens"`
	PromptTokens        int64             `json:"prompt_tokens"`
	CacheReadTokens     int64             `json:"cache_read_tokens"`
	CacheCreationTokens int64             `json:"cache_creation_tokens"`
	ThinkingTokens      int64             `json:"thinking_tokens"`
	CostUSD             float64           `json:"cost_usd"`
	CacheCostUSD        float64           `json:"cache_cost_usd"`
	InputRate           float64           `json:"input_rate"`
	OutputRate          float64           `json:"output_rate"`
	DiscountPercent     float64           `json:"discount_percent"`
	GlobalDiscount      float64           `json:"global_discount"`
	Labels              map[string]string `json:"labels"`
	Attributes          map[string]string `json:"attributes"`
}

func spanToDorisRow(sp storage.Span) dorisSpanRow {
	st := sp.StartTime.UTC()
	if st.IsZero() {
		st = time.Now().UTC()
	}
	et := sp.EndTime.UTC()
	if et.IsZero() {
		et = st
	}
	durMs := sp.Duration.Milliseconds()
	if durMs == 0 && et.After(st) {
		durMs = et.Sub(st).Milliseconds()
	}

	taskID := sp.JobID
	if taskID == "" {
		taskID = sp.Labels["task_id"]
	}
	if taskID == "" {
		taskID = sp.Attributes["task_id"]
	}

	row := dorisSpanRow{
		StartTime:    st.Format(dorisTimeFormat),
		SpanID:       sp.SpanID,
		TraceID:      sp.TraceID,
		ParentSpanID: sp.ParentSpanID,
		Name:         sp.Name,
		Kind:         formatKindString(sp.Kind),
		Status:       formatStatusString(sp.Status),
		// Zero-PHI: omit free-form status_message in Doris cold storage.
		StatusMessage: "",
		EndTime:       et.Format(dorisTimeFormat),
		DurationMs:    durMs,
		ProjectID:     sp.ProjectID,
		Environment:   sp.Environment,
		ServiceName:   sp.ServiceName,
		UserID:        sp.UserID,
		SessionID:     sp.SessionID,
		TenantID:      sp.TenantID,
		TaskID:        taskID,
		JobID:         sp.JobID,
		TraceGroup:    sp.TraceGroup,
		Labels:        scrubMap(sp.Labels),
		Attributes:    scrubMap(sp.Attributes),
	}

	if sp.GenAI != nil {
		row.Model = sp.GenAI.Model
		row.Provider = sp.GenAI.Provider
		row.InputTokens = sp.GenAI.InputTokens
		row.OutputTokens = sp.GenAI.OutputTokens
		row.TotalTokens = sp.GenAI.TotalTokens
		row.PromptTokens = sp.GenAI.PromptTokens
		row.CacheReadTokens = sp.GenAI.CacheReadTokens
		row.CacheCreationTokens = sp.GenAI.CacheCreationTokens
		row.ThinkingTokens = sp.GenAI.ThinkingTokens
		row.CostUSD = sp.GenAI.CostUSD
		row.CacheCostUSD = sp.GenAI.CacheCostUSD
		row.InputRate = sp.GenAI.InputRate
		row.OutputRate = sp.GenAI.OutputRate
		row.DiscountPercent = sp.GenAI.DiscountPercent
		row.GlobalDiscount = sp.GenAI.GlobalDiscount
	}

	return row
}

func encodeNDJSONLine(sp storage.Span) ([]byte, error) {
	return json.Marshal(spanToDorisRow(sp))
}
