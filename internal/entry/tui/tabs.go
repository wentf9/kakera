package tui

import (
	"fmt"

	"github.com/wentf9/kakera/internal/entry/cli"
)

//kakera:failclosed
type statusTab uint8

const (
	statusTabInvalid statusTab = iota
	statusTabAll
	statusTabActive
	statusTabWaiting
	statusTabStopped
)

func allStatusTabs() [4]statusTab {
	return [4]statusTab{
		statusTabAll,
		statusTabActive,
		statusTabWaiting,
		statusTabStopped,
	}
}

func (t statusTab) IsValid() bool {
	switch t {
	case statusTabAll, statusTabActive, statusTabWaiting, statusTabStopped:
		return true
	case statusTabInvalid:
		return false
	default:
		return false
	}
}

func (t statusTab) String() string {
	switch t {
	case statusTabAll:
		return "all"
	case statusTabActive:
		return "active"
	case statusTabWaiting:
		return "waiting"
	case statusTabStopped:
		return "stopped"
	case statusTabInvalid:
		return "invalid"
	default:
		return "invalid"
	}
}

func (t statusTab) Label() string {
	switch t {
	case statusTabAll:
		return "All"
	case statusTabActive:
		return "Active"
	case statusTabWaiting:
		return "Waiting"
	case statusTabStopped:
		return "Stopped"
	case statusTabInvalid:
		return ""
	default:
		return ""
	}
}

func (t statusTab) APIStateParam() string {
	switch t {
	case statusTabAll:
		return ""
	case statusTabActive:
		return "active,resolving,verifying,finalizing,seeding"
	case statusTabWaiting:
		return "pending,paused"
	case statusTabStopped:
		return "completed,error,removed"
	case statusTabInvalid:
		return ""
	default:
		return ""
	}
}

func (t statusTab) Next() statusTab {
	switch t {
	case statusTabAll:
		return statusTabActive
	case statusTabActive:
		return statusTabWaiting
	case statusTabWaiting:
		return statusTabStopped
	case statusTabStopped:
		return statusTabAll
	case statusTabInvalid:
		return statusTabInvalid
	default:
		return statusTabInvalid
	}
}

func (t statusTab) Prev() statusTab {
	switch t {
	case statusTabAll:
		return statusTabStopped
	case statusTabActive:
		return statusTabAll
	case statusTabWaiting:
		return statusTabActive
	case statusTabStopped:
		return statusTabWaiting
	case statusTabInvalid:
		return statusTabInvalid
	default:
		return statusTabInvalid
	}
}

func (t statusTab) Count(stats cli.StatsDTO) int {
	switch t {
	case statusTabAll:
		if len(stats.Counts) > 0 {
			total := 0
			for _, n := range stats.Counts {
				total += n
			}
			return total
		}
		return stats.NumActive + stats.NumWaiting + stats.NumStopped
	case statusTabActive:
		return stats.NumActive
	case statusTabWaiting:
		return stats.NumWaiting
	case statusTabStopped:
		return stats.NumStopped
	case statusTabInvalid:
		return 0
	default:
		return 0
	}
}

func (t statusTab) emptyListMessage(filterQuery string) string {
	if filterQuery != "" {
		switch t {
		case statusTabActive:
			return fmt.Sprintf("No active tasks matching %q", filterQuery)
		case statusTabWaiting:
			return fmt.Sprintf("No waiting tasks matching %q", filterQuery)
		case statusTabStopped:
			return fmt.Sprintf("No stopped tasks matching %q", filterQuery)
		case statusTabAll, statusTabInvalid:
			return fmt.Sprintf("No tasks matching %q", filterQuery)
		default:
			return fmt.Sprintf("No tasks matching %q", filterQuery)
		}
	}
	switch t {
	case statusTabActive:
		return "No active tasks"
	case statusTabWaiting:
		return "No waiting tasks"
	case statusTabStopped:
		return "No stopped tasks"
	case statusTabAll, statusTabInvalid:
		return "No tasks"
	default:
		return "No tasks"
	}
}

//kakera:failclosed
type detailTab uint8

const (
	detailTabInvalid detailTab = iota
	detailTabOverview
	detailTabFiles
	detailTabPeers
	detailTabChunks
)

func allDetailTabs() [4]detailTab {
	return [4]detailTab{
		detailTabOverview,
		detailTabFiles,
		detailTabPeers,
		detailTabChunks,
	}
}

func (t detailTab) IsValid() bool {
	switch t {
	case detailTabOverview, detailTabFiles, detailTabPeers, detailTabChunks:
		return true
	case detailTabInvalid:
		return false
	default:
		return false
	}
}

func (t detailTab) String() string {
	switch t {
	case detailTabOverview:
		return "overview"
	case detailTabFiles:
		return "files"
	case detailTabPeers:
		return "peers"
	case detailTabChunks:
		return "chunks"
	case detailTabInvalid:
		return "invalid"
	default:
		return "invalid"
	}
}

func (t detailTab) Label() string {
	switch t {
	case detailTabOverview:
		return "Overview"
	case detailTabFiles:
		return "Files"
	case detailTabPeers:
		return "Peers"
	case detailTabChunks:
		return "Chunks"
	case detailTabInvalid:
		return ""
	default:
		return ""
	}
}

func (t detailTab) Next() detailTab {
	switch t {
	case detailTabOverview:
		return detailTabFiles
	case detailTabFiles:
		return detailTabPeers
	case detailTabPeers:
		return detailTabChunks
	case detailTabChunks:
		return detailTabOverview
	case detailTabInvalid:
		return detailTabInvalid
	default:
		return detailTabInvalid
	}
}

func (t detailTab) Prev() detailTab {
	switch t {
	case detailTabOverview:
		return detailTabChunks
	case detailTabFiles:
		return detailTabOverview
	case detailTabPeers:
		return detailTabFiles
	case detailTabChunks:
		return detailTabPeers
	case detailTabInvalid:
		return detailTabInvalid
	default:
		return detailTabInvalid
	}
}
