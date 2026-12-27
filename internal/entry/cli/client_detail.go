package cli

import (
	"context"
	"fmt"
	"net/http"

	"github.com/wentf9/kakera/core/domain/task"
)

type TaskSegmentDTO struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
}

type TaskPeerDTO struct {
	PeerID        string `json:"peer_id"`
	IP            string `json:"ip"`
	Port          int    `json:"port"`
	Bitfield      string `json:"bitfield,omitempty"`
	AmChoking     bool   `json:"am_choking"`
	PeerChoking   bool   `json:"peer_choking"`
	Seeder        bool   `json:"seeder"`
	DownloadSpeed int64  `json:"download_speed"`
	UploadSpeed   int64  `json:"upload_speed"`
}

type TaskPeersDTO struct {
	GID   string        `json:"gid"`
	Peers []TaskPeerDTO `json:"peers"`
}

type PatchTaskFileItem struct {
	Index    int   `json:"index"`
	Selected *bool `json:"selected,omitempty"`
	Priority *int  `json:"priority,omitempty"`
}

type PatchTaskFilesRequest struct {
	Files []PatchTaskFileItem `json:"files"`
}

func (c *APIClient) GetTaskPeers(ctx context.Context, gid string) (TaskPeersDTO, error) {
	if !c.IsValid() {
		return TaskPeersDTO{}, ErrInvalidAPIConfig
	}
	cleanGID, err := parseCLIValidGID(gid)
	if err != nil {
		return TaskPeersDTO{}, err
	}
	var out TaskPeersDTO
	if err := c.doJSON(ctx, http.MethodGet, "/api/v2/tasks/"+cleanGID+"/peers", nil, nil, &out); err != nil {
		return TaskPeersDTO{}, err
	}
	if out.GID == "" {
		out.GID = cleanGID
	}
	if out.Peers == nil {
		out.Peers = []TaskPeerDTO{}
	}
	return out, nil
}

func (c *APIClient) PatchTaskFiles(ctx context.Context, gid string, req PatchTaskFilesRequest) (TaskDTO, error) {
	if !c.IsValid() {
		return TaskDTO{}, ErrInvalidAPIConfig
	}
	cleanGID, err := parseCLIValidGID(gid)
	if err != nil {
		return TaskDTO{}, err
	}
	if len(req.Files) == 0 {
		return TaskDTO{}, fmt.Errorf("%w: at least one file patch is required", ErrInvalidArgs)
	}
	seen := make(map[int]struct{}, len(req.Files))
	for _, item := range req.Files {
		if item.Index < 1 {
			return TaskDTO{}, fmt.Errorf("%w: file index %d must be >= 1", ErrInvalidArgs, item.Index)
		}
		if _, dup := seen[item.Index]; dup {
			return TaskDTO{}, fmt.Errorf("%w: duplicate file index %d", ErrInvalidArgs, item.Index)
		}
		seen[item.Index] = struct{}{}
		if item.Selected == nil && item.Priority == nil {
			return TaskDTO{}, fmt.Errorf("%w: file %d must specify selected and/or priority", ErrInvalidArgs, item.Index)
		}
		if item.Priority != nil {
			p := *item.Priority
			if p < task.FilePriorityLow || p > task.FilePriorityHighest {
				return TaskDTO{}, fmt.Errorf("%w: file %d priority %d out of range [%d, %d]",
					ErrInvalidArgs, item.Index, p, task.FilePriorityLow, task.FilePriorityHighest)
			}
		}
	}
	var out TaskDTO
	if err := c.doJSON(ctx, http.MethodPatch, "/api/v2/tasks/"+cleanGID+"/files", nil, req, &out); err != nil {
		return TaskDTO{}, err
	}
	return out, nil
}
