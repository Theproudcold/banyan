package transfer

import (
	"errors"
	"path"
	"strings"

	"banyan/internal/protocol"
)

// ValidateFetchRequest checks the options shared by the Hub and Worker.
// The Hub separately requires and resolves dest_dir for pulls.
func ValidateFetchRequest(input protocol.FetchFilesRequest) error {
	if strings.TrimSpace(input.SourceDir) == "" {
		return errors.New("source_dir is required")
	}
	listOptions := input.MaxDepth != 0 || input.Glob != ""
	sliceOptions := input.Offset != 0 || input.Tail || input.Grep != ""
	pullOptions := len(input.Paths) != 0 || input.DestDir != "" || input.DryRun
	switch input.Mode {
	case "list":
		if input.Path != "" || sliceOptions || input.Raw || pullOptions {
			return errors.New("list accepts only max_depth, glob, and limit")
		}
		if input.MaxDepth < 0 || input.MaxDepth > 5 {
			return errors.New("max_depth must be between 1 and 5")
		}
		if input.Limit < 0 || input.Limit > 1000 {
			return errors.New("list limit must be between 1 and 1000")
		}
		if input.Glob != "" {
			if _, err := path.Match(input.Glob, ""); err != nil {
				return errors.New("invalid glob")
			}
		}
	case "read":
		if listOptions || pullOptions {
			return errors.New("read accepts only path, offset, limit, tail, grep, and raw")
		}
		if input.Path == "" {
			return errors.New("path is required for read")
		}
		if input.Tail && input.Offset != 0 {
			return errors.New("offset and tail cannot be combined")
		}
		if input.Raw && (sliceOptions || input.Limit != 0) {
			return errors.New("raw cannot be combined with offset, limit, tail, or grep")
		}
		if input.Offset < 0 || input.Limit < 0 {
			return errors.New("offset and limit must be positive when specified")
		}
		if len(input.Grep) > 4096 {
			return errors.New("grep exceeds 4096 bytes")
		}
		return ValidatePath(input.Path)
	case "pull":
		if listOptions || sliceOptions || input.Path != "" || input.Raw || input.Limit != 0 {
			return errors.New("pull accepts only paths, dest_dir, and dry_run")
		}
		if len(input.Paths) == 0 {
			return errors.New("paths are required for pull")
		}
		return ValidatePaths(input.Paths)
	default:
		return errors.New("mode must be list, read, or pull")
	}
	return nil
}
