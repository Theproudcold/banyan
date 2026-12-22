package protocol

type HealthRow struct {
	Group       string `json:"group"`
	Name        string `json:"name"`
	Total       int    `json:"total"`
	Failed      int    `json:"failed"`
	Timeouts    int    `json:"timeouts"`
	Cancelled   int    `json:"cancelled"`
	P50MS       int64  `json:"p50_ms"`
	P95MS       int64  `json:"p95_ms"`
	MainFailure string `json:"main_failure,omitempty"`
}
