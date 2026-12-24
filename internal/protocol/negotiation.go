package protocol

import (
	"errors"
	"slices"
)

const (
	Version          = 1
	DefaultChunkSize = 256 << 10
	MinChunkSize     = 16 << 10
	Chunked          = "chunked_transfer"
	Binary           = "binary_payload"
	Resume           = "resume"
)

type Negotiation struct {
	ProtocolVersion    int      `json:"protocol_version,omitempty"`
	MinProtocolVersion int      `json:"min_protocol_version,omitempty"`
	Features           []string `json:"features,omitempty"`
	ChunkSize          int      `json:"chunk_size,omitempty"`
}

func Offer() Negotiation {
	return Negotiation{ProtocolVersion: Version, MinProtocolVersion: Version, Features: []string{Chunked, Binary, Resume}, ChunkSize: DefaultChunkSize}
}

var ErrVersion = errors.New("incompatible worker protocol version")

// An absent version is the legacy, text-only protocol. Unknown features
// are ignored; this implementation only supports chunks in binary frames.
func (n Negotiation) Select(binary bool) (Negotiation, error) {
	if n.ProtocolVersion == 0 && n.MinProtocolVersion == 0 {
		return Negotiation{}, nil
	}
	if n.MinProtocolVersion < 0 || n.MinProtocolVersion > Version || n.ProtocolVersion < Version {
		return Negotiation{}, ErrVersion
	}
	result := Negotiation{ProtocolVersion: Version, MinProtocolVersion: Version}
	if binary && slices.Contains(n.Features, Chunked) && slices.Contains(n.Features, Binary) &&
		(n.ChunkSize == 0 || n.ChunkSize >= MinChunkSize) {
		result = Offer()
		if n.ChunkSize > 0 {
			result.ChunkSize = min(n.ChunkSize, DefaultChunkSize)
		}
		if !slices.Contains(n.Features, Resume) {
			result.Features = result.Features[:2]
		}
	}
	return result, nil
}

type TransportStats struct {
	BytesPerSec  uint64 `json:"bytes_per_sec,omitempty"`
	QueuedBytes  int64  `json:"queued_bytes"`
	MaxWaitMS    int64  `json:"max_wait_ms"`
	Drops        uint64 `json:"drops"`
	SentChunks   uint64 `json:"sent_chunks"`
	ResumedBytes uint64 `json:"resumed_bytes"`
}

type NetworkMetrics struct {
	AutoRetry       bool    `json:"auto_retry,omitempty"`
	Promoted        bool    `json:"promoted,omitempty"`
	PunchFailure    string  `json:"punch_failure,omitempty"`
	Region          string  `json:"region,omitempty"`
	ExecutionMS     float64 `json:"-"`
	EstimatedOutput uint64  `json:"-"`
	EstimatedInput  uint64  `json:"-"`
	Path            string  `json:"path,omitempty"`
	RTTMillis       float64 `json:"rtt_ms,omitempty"`
	ToWorker        uint64  `json:"to_worker_bps,omitempty"`
	ToHub           uint64  `json:"to_hub_bps,omitempty"`
	Reconnects      int     `json:"reconnects_10m,omitempty"`
	CacheHits       uint64  `json:"cache_hits,omitempty"`
	CacheProbes     uint64  `json:"cache_probes,omitempty"`
	Cached          bool    `json:"-"`
}
