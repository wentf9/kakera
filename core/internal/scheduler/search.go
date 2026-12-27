package scheduler

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

type TaskFilter struct {
	Query         string
	States        []task.TaskStateKind
	Protocols     []task.Protocol
	Category      algebraic.Option[task.CategoryName]
	Uncategorized bool
	Tags          []task.TagName
	Untagged      bool
	Offset        int
	Limit         int
}

func (f TaskFilter) Validate() error {
	if f.Offset < 0 {
		return fmt.Errorf("%w: negative offset %d", ErrInvalidOption, f.Offset)
	}
	if f.Limit < 0 {
		return fmt.Errorf("%w: negative limit %d", ErrInvalidOption, f.Limit)
	}
	for _, st := range f.States {
		if !st.IsValid() {
			return fmt.Errorf("%w: invalid task state %v", ErrInvalidOption, st)
		}
	}
	for _, p := range f.Protocols {
		if !p.IsValid() {
			return fmt.Errorf("%w: invalid task protocol %v", ErrInvalidOption, p)
		}
	}
	if f.Category.IsSome() && f.Uncategorized {
		return fmt.Errorf("%w: category and uncategorized filters are mutually exclusive", ErrInvalidOption)
	}
	if cat, ok := f.Category.Get(); ok && !cat.IsValid() {
		return fmt.Errorf("%w: invalid category filter", ErrInvalidOption)
	}
	if len(f.Tags) > 0 && f.Untagged {
		return fmt.Errorf("%w: tags and untagged filters are mutually exclusive", ErrInvalidOption)
	}
	for i, tg := range f.Tags {
		if !tg.IsValid() {
			return fmt.Errorf("%w: invalid tag filter at index %d", ErrInvalidOption, i)
		}
	}
	return nil
}

func (f TaskFilter) Clone() TaskFilter {
	return TaskFilter{
		Query:         f.Query,
		States:        slices.Clone(f.States),
		Protocols:     slices.Clone(f.Protocols),
		Category:      f.Category,
		Uncategorized: f.Uncategorized,
		Tags:          slices.Clone(f.Tags),
		Untagged:      f.Untagged,
		Offset:        f.Offset,
		Limit:         f.Limit,
	}
}

type SearchResult struct {
	Items []*task.Task
	Total int
}

type StateCounts struct {
	Pending           int
	Resolving         int
	Active            int
	Paused            int
	Verifying         int
	Finalizing        int
	Seeding           int
	Completed         int
	Error             int
	Removed           int
	ActiveConnections int
	DownloadSpeed     int64
	UploadSpeed       int64
}

func (s *Scheduler) SearchTasks(ctx context.Context, filter TaskFilter) (SearchResult, error) {
	if err := s.checkOpen(ctx); err != nil {
		return SearchResult{}, err
	}
	if err := filter.Validate(); err != nil {
		return SearchResult{}, err
	}
	reply := make(chan searchResult, 1)
	if err := s.sendAcquire(ctx, reqSearchTasks{ctx: ctx, filter: filter.Clone(), reply: reply}); err != nil {
		return SearchResult{}, err
	}
	select {
	case res := <-reply:
		return res.res, res.err
	case <-s.actor.Done():
		return SearchResult{}, ErrSchedulerClosed
	case <-ctx.Done():
		return SearchResult{}, ctx.Err()
	}
}

func (s *Scheduler) StateCounts(ctx context.Context) (StateCounts, error) {
	if err := s.checkOpen(ctx); err != nil {
		return StateCounts{}, err
	}
	reply := make(chan stateCountsResult, 1)
	if err := s.sendAcquire(ctx, reqStateCounts{ctx: ctx, reply: reply}); err != nil {
		return StateCounts{}, err
	}
	select {
	case res := <-reply:
		return res.counts, res.err
	case <-s.actor.Done():
		return StateCounts{}, ErrSchedulerClosed
	case <-ctx.Done():
		return StateCounts{}, ctx.Err()
	}
}

func (s *Scheduler) handleSearchTasks(ctx context.Context, filter TaskFilter) (SearchResult, error) {
	if err := filter.Validate(); err != nil {
		return SearchResult{}, err
	}
	plan := buildSearchPlan(filter)
	matched, err := s.collectMatchedTasks(ctx, plan)
	if err != nil {
		return SearchResult{}, err
	}
	slices.SortFunc(matched, compareTaskQueueAsc)
	return paginateMatchedTasks(matched, filter.Offset, filter.Limit), nil
}

type searchPlan struct {
	query          string
	stateSet       map[task.TaskStateKind]bool
	protoSet       map[task.Protocol]bool
	category       algebraic.Option[task.CategoryName]
	uncategorized  bool
	tags           []task.TagName
	untagged       bool
	wantLive       bool
	wantTerminal   bool
	terminalStates []task.TaskStateKind
}

func buildSearchPlan(filter TaskFilter) searchPlan {
	plan := searchPlan{
		query:         strings.ToLower(strings.TrimSpace(filter.Query)),
		category:      filter.Category,
		uncategorized: filter.Uncategorized,
		tags:          slices.Clone(filter.Tags),
		untagged:      filter.Untagged,
	}
	if len(filter.Protocols) > 0 {
		plan.protoSet = make(map[task.Protocol]bool, len(filter.Protocols))
		for _, p := range filter.Protocols {
			plan.protoSet[p] = true
		}
	}
	if len(filter.States) == 0 {
		plan.wantLive = true
		plan.wantTerminal = true
		plan.terminalStates = []task.TaskStateKind{task.StateCompleted, task.StateError, task.StateRemoved}
		return plan
	}
	plan.stateSet = make(map[task.TaskStateKind]bool, len(filter.States))
	for _, st := range filter.States {
		if plan.stateSet[st] {
			continue
		}
		plan.stateSet[st] = true
		if st.IsTerminal() {
			plan.wantTerminal = true
			plan.terminalStates = append(plan.terminalStates, st)
		} else {
			plan.wantLive = true
		}
	}
	return plan
}

func (s *Scheduler) collectMatchedTasks(ctx context.Context, plan searchPlan) ([]*task.Task, error) {
	var matched []*task.Task
	var seen map[task.TaskID]bool
	if plan.wantLive {
		seen = make(map[task.TaskID]bool, len(s.tasks))
		for _, e := range s.tasks {
			seen[e.task.ID] = true
			if matchesSearchPlan(&e.task, plan) {
				matched = append(matched, &e.task)
			}
		}
	}
	if plan.wantTerminal {
		stopped, err := s.cfg.repo.ListTasks(ctx, ports.TaskQuery{
			States:        plan.terminalStates,
			Category:      plan.category,
			Uncategorized: plan.uncategorized,
			Tags:          plan.tags,
			Untagged:      plan.untagged,
			Order:         ports.TaskOrderQueueAsc,
		})
		if err != nil {
			return nil, mapRepoErr(err)
		}
		for _, t := range stopped {
			if seen != nil && seen[t.ID] {
				continue
			}
			if matchesSearchPlan(t, plan) {
				matched = append(matched, t)
			}
		}
	}
	return matched, nil
}

func matchesSearchPlan(t *task.Task, plan searchPlan) bool {
	if len(plan.stateSet) > 0 && !plan.stateSet[t.State] {
		return false
	}
	if len(plan.protoSet) > 0 && !plan.protoSet[t.Protocol] {
		return false
	}
	if !matchesSearchTaxonomy(t, plan) {
		return false
	}
	if plan.query == "" {
		return true
	}
	return matchesSearchText(t, plan.query)
}

func matchesSearchTaxonomy(t *task.Task, plan searchPlan) bool {
	if cat, ok := plan.category.Get(); ok {
		tc, has := t.Category.Get()
		if !has || !tc.Equal(cat) {
			return false
		}
	}
	if plan.uncategorized && t.Category.IsSome() {
		return false
	}
	for _, want := range plan.tags {
		if !slices.Contains(t.Tags, want) {
			return false
		}
	}
	if plan.untagged && len(t.Tags) > 0 {
		return false
	}
	return true
}

func matchesSearchText(t *task.Task, query string) bool {
	if strings.Contains(strings.ToLower(t.GID.String()), query) || strings.Contains(strings.ToLower(t.Name), query) {
		return true
	}
	if cat, ok := t.Category.Get(); ok && strings.Contains(strings.ToLower(cat.String()), query) {
		return true
	}
	for _, tg := range t.Tags {
		if strings.Contains(strings.ToLower(tg.String()), query) {
			return true
		}
	}
	for _, rawURI := range t.URIs {
		if strings.Contains(strings.ToLower(redact.URL(rawURI)), query) {
			return true
		}
	}
	return false
}

func compareTaskQueueAsc(a, b *task.Task) int {
	if c := cmp.Compare(a.QueueOrder, b.QueueOrder); c != 0 {
		return c
	}
	return cmp.Compare(a.ID, b.ID)
}

func paginateMatchedTasks(matched []*task.Task, offset, limit int) SearchResult {
	total := len(matched)
	if offset >= total {
		return SearchResult{Items: []*task.Task{}, Total: total}
	}
	count := total - offset
	if limit > 0 && limit < count {
		count = limit
	}
	items := make([]*task.Task, count)
	for i := range count {
		cp := matched[offset+i].Clone()
		items[i] = &cp
	}
	return SearchResult{
		Items: items,
		Total: total,
	}
}

func (s *Scheduler) handleStateCounts(ctx context.Context) (StateCounts, error) {
	repoCounts, err := s.cfg.repo.CountByState(ctx)
	if err != nil {
		return StateCounts{}, mapRepoErr(err)
	}
	counts := StateCounts{
		Completed: repoCounts[task.StateCompleted],
		Error:     repoCounts[task.StateError],
		Removed:   repoCounts[task.StateRemoved],
	}
	for _, e := range s.tasks {
		incrementLiveStateCount(&counts, e.task.State)
		if isActiveReportState(e.task.State) {
			counts.ActiveConnections += e.task.Progress.Connections
			counts.DownloadSpeed += e.task.Progress.DownloadSpeed
			counts.UploadSpeed += e.task.Progress.UploadSpeed
		}
	}
	return counts, nil
}

func incrementLiveStateCount(counts *StateCounts, st task.TaskStateKind) {
	switch st {
	case task.StatePending:
		counts.Pending++
	case task.StateResolving:
		counts.Resolving++
	case task.StateActive:
		counts.Active++
	case task.StatePaused:
		counts.Paused++
	case task.StateVerifying:
		counts.Verifying++
	case task.StateFinalizing:
		counts.Finalizing++
	case task.StateSeeding:
		counts.Seeding++
	case task.StateCompleted, task.StateError, task.StateRemoved:
	default:
	}
}
