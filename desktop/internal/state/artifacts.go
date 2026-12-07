package state

import (
	"context"
	"encoding/base64"
	"errors"
	"strconv"
	"strings"
	"time"

	"banyan/desktop/internal/client"
	"banyan/internal/logclean"
	"banyan/internal/protocol"
)

type TextArtifact struct {
	Busy                             bool
	Error, ID, Grep, Text            string
	Offset, Limit, Total, NextOffset int
	Truncated, Inline                bool
}

type ImageArtifact struct {
	Busy            bool
	Error, ID, MIME string
	data            string
	Revision        uint64
}

func (i ImageArtifact) HasData() bool { return i.data != "" }

func (i ImageArtifact) Bytes() []byte { return []byte(i.data) }

const (
	logSlot = iota
	diffSlot
	imageSlot
)

func (s *AppStore) artifact(slot int, start func(), read func(context.Context, *client.API, protocol.JobRecord) func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.snap.SelectedJob == nil {
		return
	}
	if cancel := s.cancelArtifact[slot]; cancel != nil {
		cancel()
	}
	ctx, cancel := context.WithCancel(s.selectionContext)
	s.cancelArtifact[slot] = cancel
	s.artifactRevision[slot]++
	version := s.artifactRevision[slot]
	start()
	if slot == imageSlot {
		s.snap.Image.Revision = version
	}
	s.changedLocked()
	api, job := s.api, *s.snap.SelectedJob
	s.wg.Go(func() {
		defer cancel()
		finish := read(ctx, api, job)
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closing || s.artifactRevision[slot] != version {
			return
		}
		finish()
		if slot == imageSlot {
			s.snap.Image.Revision = version
		}
		s.cancelArtifact[slot] = nil
		s.changedLocked()
	})
}

func (s *AppStore) LoadLogArtifact(nodeID, artifactID string, offset, limit int, grep string) {
	s.loadText(logSlot, nodeID, artifactID, offset, limit, grep)
}

func (s *AppStore) LoadDiffArtifact(nodeID, artifactID string, offset, limit int) {
	s.loadText(diffSlot, nodeID, artifactID, offset, limit, "")
}

func (s *AppStore) loadText(slot int, nodeID, id string, offset, limit int, grep string) {
	initial := TextArtifact{ID: id, Offset: max(1, offset), Limit: min(200, max(1, limit)), Grep: grep}
	destination := &s.snap.Log
	if slot == diffSlot {
		destination = &s.snap.Diff
	}
	s.artifact(slot, func() {
		*destination = initial
		destination.Busy = true
	}, func(ctx context.Context, api *client.API, job protocol.JobRecord) func() {
		result := initial
		switch {
		case slot == diffSlot && job.DiffPatch != "":
			result.Inline = true
			text, err := inlineDiff(job)
			result.Text = text
			if err != nil {
				result.Error = err.Error()
			}
		case api == nil:
			result.Error = "请先连接主机"
		default:
			page, err := api.ReadArtifact(ctx, nodeID, protocol.ReadArtifactRequest{
				ArtifactID: id, OffsetLine: result.Offset, LimitLines: result.Limit, Grep: grep,
			})
			if err != nil {
				result.Error = err.Error()
			} else {
				result.Text = strings.Join(page.Lines, "\n")
				result.Total, result.NextOffset, result.Truncated = page.TotalLines, page.NextOffset, page.Truncated
				if result.NextOffset == 0 && len(page.Lines) == result.Limit && result.Offset+result.Limit <= page.TotalLines {
					result.NextOffset = result.Offset + result.Limit
				}
			}
		}
		return func() { *destination = result }
	})
}

func inlineDiff(job protocol.JobRecord) (string, error) {
	switch strings.ToLower(job.DiffPatchEncoding) {
	case "", "plain", "text", "utf-8":
		return job.DiffPatch, nil
	case "base64":
		raw, err := base64.StdEncoding.DecodeString(job.DiffPatch)
		if err == nil {
			return string(raw), nil
		}
		return "", errors.New("任务内的补丁编码有误")
	default:
		return "", errors.New("无法识别任务内补丁的编码")
	}
}

func InlineImageID(index int) string { return ":" + strconv.Itoa(index) }

func (s *AppStore) LoadImageArtifact(nodeID, artifactID string) {
	s.artifact(imageSlot, func() {
		s.snap.Image = ImageArtifact{ID: artifactID, Busy: true}
	}, func(ctx context.Context, api *client.API, job protocol.JobRecord) func() {
		result := ImageArtifact{ID: artifactID}
		var raw []byte
		var err error
		if indexText, ok := strings.CutPrefix(artifactID, ":"); ok {
			index, indexErr := strconv.Atoi(indexText)
			if indexErr != nil || job.Plugin == nil || index < 0 || index >= len(job.Plugin.Images) {
				err = errors.New("任务内找不到这张截图")
			} else {
				image := job.Plugin.Images[index]
				result.MIME = image.MIMEType
				if len(image.Data) > base64.StdEncoding.EncodedLen(logclean.MaxRawArtifactBytes) {
					err = errors.New("原图超过 16 MiB")
				} else {
					raw, err = base64.StdEncoding.DecodeString(image.Data)
					if err != nil || len(raw) == 0 || len(raw) > logclean.MaxRawArtifactBytes {
						err = errors.New("任务内的截图内容有误")
					}
				}
			}
		} else if api == nil {
			err = errors.New("请先连接主机")
		} else {
			raw, result.MIME, err = api.ReadRawImage(ctx, nodeID, artifactID)
		}
		if err != nil {
			result.Error = err.Error()
		} else {
			result.data = string(raw)
		}
		return func() { s.snap.Image = result }
	})
}

// ReadFullDiff fetches a complete patch for clipboard or export, independent of
// the detail page cursor. Switching tasks cancels the read before delivery.
func (s *AppStore) ReadFullDiff(done func(string, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.snap.SelectedJob == nil {
		return
	}
	ctx, api, job := s.selectionContext, s.api, *s.snap.SelectedJob
	s.wg.Go(func() {
		ctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		var patch string
		var err error
		if job.DiffPatch != "" {
			patch, err = inlineDiff(job)
		} else if api == nil || job.DiffArtifactID == "" {
			err = errors.New("没有可导出的补丁")
		} else {
			var out strings.Builder
			for offset := 1; ; {
				page, readErr := api.ReadArtifact(ctx, job.NodeID, protocol.ReadArtifactRequest{
					ArtifactID: job.DiffArtifactID, OffsetLine: offset, LimitLines: logclean.MaxSliceLines,
				})
				if readErr != nil {
					err = readErr
					break
				}
				if page.LinesClipped || page.Truncated && offset+len(page.Lines) > page.TotalLines {
					err = errors.New("补丁包含被截断的行，无法导出完整补丁")
					break
				}
				for _, line := range page.Lines {
					out.WriteString(line)
					out.WriteByte('\n')
				}
				if out.Len() > logclean.MaxRawArtifactBytes {
					err = errors.New("补丁超过 16 MiB，无法一次导出")
					break
				}
				offset += len(page.Lines)
				if offset > page.TotalLines || len(page.Lines) == 0 {
					patch = out.String()
					break
				}
			}
		}
		done(patch, err)
	})
}
