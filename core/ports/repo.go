package ports

import (
	"context"
	"fmt"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
)

//kakera:failclosed
type TaskOrder uint8

const (
	TaskOrderInvalid TaskOrder = iota
	TaskOrderQueueAsc
	TaskOrderCompletedDesc
)

func AllTaskOrders() []TaskOrder {
	return []TaskOrder{TaskOrderQueueAsc, TaskOrderCompletedDesc}
}

func (o TaskOrder) IsValid() bool {
	switch o {
	case TaskOrderQueueAsc, TaskOrderCompletedDesc:
		return true
	default:
		return false
	}
}

func (o TaskOrder) String() string {
	switch o {
	case TaskOrderQueueAsc:
		return "queue-asc"
	case TaskOrderCompletedDesc:
		return "completed-desc"
	default:
		return "invalid"
	}
}

const NoLimit = 0

type TaskQuery struct {
	States        []task.TaskStateKind
	Category      algebraic.Option[task.CategoryName]
	Uncategorized bool
	Tags          []task.TagName
	Untagged      bool
	Order         TaskOrder
	Offset        int
	Limit         int
}

func (q TaskQuery) Validate() error {
	if !q.Order.IsValid() {
		return fmt.Errorf("%w: invalid task order %v", ErrInvalidArgument, q.Order)
	}
	if q.Offset < 0 {
		return fmt.Errorf("%w: negative offset %d", ErrInvalidArgument, q.Offset)
	}
	if q.Limit < 0 {
		return fmt.Errorf("%w: negative limit %d", ErrInvalidArgument, q.Limit)
	}
	for _, s := range q.States {
		if !s.IsValid() {
			return fmt.Errorf("%w: invalid task state filter %v", ErrInvalidArgument, s)
		}
	}
	if q.Category.IsSome() && q.Uncategorized {
		return fmt.Errorf("%w: category and uncategorized filters are mutually exclusive", ErrInvalidArgument)
	}
	if cat, ok := q.Category.Get(); ok && !cat.IsValid() {
		return fmt.Errorf("%w: invalid category filter", ErrInvalidArgument)
	}
	if len(q.Tags) > 0 && q.Untagged {
		return fmt.Errorf("%w: tags and untagged filters are mutually exclusive", ErrInvalidArgument)
	}
	for i, tag := range q.Tags {
		if !tag.IsValid() {
			return fmt.Errorf("%w: invalid tag filter at index %d", ErrInvalidArgument, i)
		}
	}
	return nil
}

type QueueOrderUpdate struct {
	ID         task.TaskID
	QueueOrder int64
}

type ProgressUpdate struct {
	ID        task.TaskID
	Progress  task.TaskProgress
	UpdatedAt time.Time
}

type TaskRepo interface {
	CreateTask(ctx context.Context, t *task.Task) error
	GetTask(ctx context.Context, id task.TaskID) (*task.Task, error)
	GetTaskByGID(ctx context.Context, gid task.GID) (*task.Task, error)
	FindByInfoHash(ctx context.Context, ih task.InfoHash) ([]*task.Task, error)
	FindByURI(ctx context.Context, uri string) ([]*task.Task, error)
	ListTasks(ctx context.Context, query TaskQuery) ([]*task.Task, error)
	CountByState(ctx context.Context) (map[task.TaskStateKind]int, error)
	UpdateTask(ctx context.Context, t *task.Task) error
	UpdateFinalizingPhase(ctx context.Context, id task.TaskID, phase task.FinalizingPhase, updatedAt time.Time) error
	UpdateQueueOrder(ctx context.Context, updates []QueueOrderUpdate, updatedAt time.Time) error
	BatchUpdateProgress(ctx context.Context, updates []ProgressUpdate) error
	DeleteTask(ctx context.Context, id task.TaskID) error
	PurgeStopped(ctx context.Context) (int64, error)
	GetGlobalOptions(ctx context.Context) (option.GlobalOptionLayer, error)
	SaveGlobalOptions(ctx context.Context, opts option.GlobalOptionLayer, updatedAt time.Time) error
	MaxTaskID(ctx context.Context) (task.TaskID, error)
	CreateCategory(ctx context.Context, cat *task.Category) error
	GetCategory(ctx context.Context, name task.CategoryName) (*task.Category, error)
	ListCategories(ctx context.Context) ([]*task.Category, error)
	UpdateCategory(ctx context.Context, cat *task.Category) error
	DeleteCategory(ctx context.Context, name task.CategoryName) (int64, error)
	CountTasksByCategory(ctx context.Context) (map[task.CategoryName]int, error)
	EnsureTags(ctx context.Context, names []task.TagName, createdAt time.Time) error
	ListTags(ctx context.Context) ([]task.TagSummary, error)
	DeleteTag(ctx context.Context, name task.TagName) (int64, error)
	Close() error
}
