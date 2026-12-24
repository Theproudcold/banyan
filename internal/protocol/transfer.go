package protocol

import "time"

type TransferFile struct {
	Path       string `json:"path"`
	Data       string `json:"data,omitempty"`
	Encoding   string `json:"encoding,omitempty"`
	SHA256     string `json:"sha256,omitempty"`
	Executable bool   `json:"executable,omitempty"`
	Delete     bool   `json:"delete,omitempty"`
}

type TransferRequest struct {
	TargetDir     string           `json:"target_dir"`
	SourceDir     string           `json:"source_dir,omitempty"`
	Paths         []string         `json:"paths,omitempty"`
	GitDirty      bool             `json:"git_dirty,omitempty"`
	Files         []TransferFile   `json:"files,omitempty"`
	Patch         string           `json:"patch,omitempty"`
	PatchEncoding string           `json:"patch_encoding,omitempty"`
	PatchSHA256   string           `json:"patch_sha256,omitempty"`
	DryRun        bool             `json:"dry_run,omitempty"`
	Selector      ScheduleSelector `json:"selector,omitempty"`
}

type TransferPayload struct {
	TransferRequest
	Warnings []string `json:"warnings,omitempty"`
}

type TransferFileResult struct {
	Path      string `json:"path"`
	Action    string `json:"action"`
	SizeBytes int    `json:"size_bytes,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
}

type TransferResult struct {
	TargetDir    string               `json:"target_dir"`
	DryRun       bool                 `json:"dry_run,omitempty"`
	PatchApplied bool                 `json:"patch_applied,omitempty"`
	PatchSHA256  string               `json:"patch_sha256,omitempty"`
	Files        []TransferFileResult `json:"files,omitempty"`
	TotalBytes   uint64               `json:"total_bytes"`
	Warnings     []string             `json:"warnings,omitempty"`
}

type FetchFilesRequest struct {
	Mode      string           `json:"mode"`
	SourceDir string           `json:"source_dir"`
	Path      string           `json:"path,omitempty"`
	Paths     []string         `json:"paths,omitempty"`
	DestDir   string           `json:"dest_dir,omitempty"`
	MaxDepth  int              `json:"max_depth,omitempty"`
	Glob      string           `json:"glob,omitempty"`
	Offset    int              `json:"offset,omitempty"`
	Limit     int              `json:"limit,omitempty"`
	Tail      bool             `json:"tail,omitempty"`
	Grep      string           `json:"grep,omitempty"`
	Raw       bool             `json:"raw,omitempty"`
	DryRun    bool             `json:"dry_run,omitempty"`
	Selector  ScheduleSelector `json:"selector,omitempty"`
}

type FetchEntry struct {
	Path      string    `json:"path"`
	Type      string    `json:"type"`
	SizeBytes int64     `json:"size_bytes,omitempty"`
	ModTime   time.Time `json:"mod_time,omitempty,omitzero"`
}

type FetchedFile struct {
	Path       string `json:"path"`
	Action     string `json:"action,omitempty"`
	SizeBytes  int    `json:"size_bytes,omitempty"`
	SHA256     string `json:"sha256,omitempty"`
	Executable bool   `json:"executable,omitempty"`
	MIMEType   string `json:"mime_type,omitempty"`
	Data       string `json:"data,omitempty"`
	Encoding   string `json:"encoding,omitempty"`
}

type FetchFilesResponse struct {
	NodeID       string        `json:"node_id,omitempty"`
	Mode         string        `json:"mode,omitempty"`
	SourceDir    string        `json:"source_dir,omitempty"`
	DestDir      string        `json:"dest_dir,omitempty"`
	DryRun       bool          `json:"dry_run,omitempty"`
	Entries      []FetchEntry  `json:"entries,omitempty"`
	Path         string        `json:"path,omitempty"`
	Lines        []string      `json:"lines,omitempty"`
	TotalLines   int           `json:"total_lines,omitempty"`
	StartOffset  int           `json:"start_offset,omitempty"`
	NextOffset   int           `json:"next_offset,omitempty"`
	LinesClipped bool          `json:"lines_clipped,omitempty"`
	Truncated    bool          `json:"truncated,omitempty"`
	SizeBytes    int64         `json:"size_bytes,omitempty"`
	SHA256       string        `json:"sha256,omitempty"`
	MIMEType     string        `json:"mime_type,omitempty"`
	Encoding     string        `json:"encoding,omitempty"`
	Data         string        `json:"data,omitempty"`
	Files        []FetchedFile `json:"files,omitempty"`
	TotalBytes   uint64        `json:"total_bytes,omitempty"`
	Error        string        `json:"error,omitempty"`
	NotFound     bool          `json:"not_found,omitempty"`
}

type SyncPayload struct {
	RepoID       string        `json:"repo_id"`
	HEAD         string        `json:"head"`
	Branch       string        `json:"branch,omitempty"`
	DiffPatch    []byte        `json:"diff_patch,omitempty"`
	Untracked    []OverlayFile `json:"untracked,omitempty"`
	SnapshotHash string        `json:"snapshot_hash"`
	Warnings     []string      `json:"warnings,omitempty"`
	Bundle       string        `json:"bundle,omitempty"`
}

type OverlayFile struct {
	Path       string `json:"path"`
	Data       []byte `json:"data"`
	Executable bool   `json:"executable,omitempty"`
}

type SyncRequest struct {
	RepoPath       string           `json:"repo_path,omitempty"`
	IncludeOverlay bool             `json:"include_overlay,omitempty"`
	Selector       ScheduleSelector `json:"selector,omitempty"`
	Snapshot       *SyncPayload     `json:"snapshot,omitempty"`
}

type SyncProbe struct {
	RepoID string `json:"repo_id"`
	HEAD   string `json:"head"`
}

type SyncResponse struct {
	RepoID       string   `json:"repo_id,omitempty"`
	HEAD         string   `json:"head,omitempty"`
	Branch       string   `json:"branch,omitempty"`
	SourceBranch string   `json:"source_branch,omitempty"`
	SnapshotHash string   `json:"snapshot_hash,omitempty"`
	HasHEAD      bool     `json:"has_head"`
	KnownCommits []string `json:"known_commits,omitempty"`
	Unchanged    bool     `json:"unchanged,omitempty"`
	Warnings     []string `json:"warnings,omitempty"`
	Error        string   `json:"error,omitempty"`
}

type ReadArtifactRequest struct {
	ArtifactID string `json:"artifact_id"`
	Kind       string `json:"kind,omitempty"`
	OffsetLine int    `json:"offset_line"`
	LimitLines int    `json:"limit_lines"`
	Grep       string `json:"grep,omitempty"`
	Tail       bool   `json:"tail,omitempty"`
}

type ReadArtifactResponse struct {
	ArtifactID   string   `json:"artifact_id"`
	Lines        []string `json:"lines"`
	TotalLines   int      `json:"total_lines"`
	StartOffset  int      `json:"start_offset,omitempty"`
	NextOffset   int      `json:"next_offset,omitempty"`
	LinesClipped bool     `json:"lines_clipped,omitempty"`
	Truncated    bool     `json:"truncated"`
	MIMEType     string   `json:"mime_type,omitempty"`
	Data         string   `json:"data,omitempty"`
	SizeBytes    int      `json:"size_bytes,omitempty"`
	Error        string   `json:"error,omitempty"`
	NotFound     bool     `json:"not_found,omitempty"`
}
