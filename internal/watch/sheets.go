package watch

import (
	"cmp"
	"context"
	"errors"
	"io"
	"regexp"
	"slices"
	"strconv"
	"time"
)

// SheetSource reads the complete current projection on every poll. Plans gets the account's
// ISU locally, never from a sheet or a plan. Return a non-nil empty list for an explicit removal;
// partial or failed responses must return an error. OpenCSV provides a fresh plain CSV stream
// for one tab. Both callbacks must carry ctx; the watcher closes the reader.
type SheetSource struct {
	Plans   func(ctx context.Context) (isu int, plans []SheetPlan, err error)
	OpenCSV func(ctx context.Context, sheetID string, gid int64) (io.ReadCloser, error)
}

type SheetPlan struct {
	SheetID string
	Cells   []SheetCell
}

// Column is the zero-based index in the saved choice. Only the unique normalized header path,
// never this index alone, can identify the current column.
type SheetCell struct {
	GID        int64
	Column     int
	HeaderHash string
}

const (
	maxSheetPlans = 128
	maxSheetCells = maxSheetPlans * 256
	maxSheetTabs  = maxSheetPlans * 50
	maxColumns    = 18278
	// At most 14 polls an hour even with jitter. Do not spend the whole watcher budget in one poll.
	tabsPerPoll = 4
)

var (
	sheetIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{20,128}$`)
	headerPattern  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	errSheetPlan   = errors.New("incomplete sheet plans")
)

type sheetTab struct {
	id  string
	gid int64
}

type selectedCell struct {
	key    digest
	header string
}

// ValidateSheetPlans rejects a partial answer before it can drop a baseline.
// Only an explicit empty list means the owner removed every selected cell.
func ValidateSheetPlans(plans []SheetPlan) error {
	if plans == nil || len(plans) > maxSheetPlans {
		return errSheetPlan
	}
	tabs := make(map[sheetTab]bool)
	total := 0
	for _, plan := range plans {
		if !sheetIDPattern.MatchString(plan.SheetID) || len(plan.Cells) == 0 || len(plan.Cells) > maxSheetCells-total {
			return errSheetPlan
		}
		total += len(plan.Cells)
		for _, c := range plan.Cells {
			if c.GID < 0 || c.GID > 999999999999 || c.Column < 0 || c.Column >= maxColumns || !headerPattern.MatchString(c.HeaderHash) {
				return errSheetPlan
			}
			tabs[sheetTab{plan.SheetID, c.GID}] = true
			if len(tabs) > maxSheetTabs {
				return errSheetPlan
			}
		}
	}
	return nil
}

// Group by tab before touching a reader. A repeated cell in a formula is still one observation.
// The saved key includes the original column, not its current position after a move.
func sheetSelection(isu int, plans []SheetPlan) (map[sheetTab][]selectedCell, error) {
	if isu < 1000 || isu > 99999999 || ValidateSheetPlans(plans) != nil {
		return nil, errSheetPlan
	}
	tabs := make(map[sheetTab][]selectedCell)
	for _, plan := range plans {
		for _, c := range plan.Cells {
			tab := sheetTab{plan.SheetID, c.GID}
			key := fields("sheet-choice-v1", strconv.Itoa(isu), tab.id, number(c.GID), strconv.Itoa(c.Column), c.HeaderHash)
			tabs[tab] = append(tabs[tab], selectedCell{key, c.HeaderHash})
		}
	}
	return tabs, nil
}

// nextTab belongs to one watcher's serial poll loop. Never retain a sheet id between polls.
func (s SheetSource) fetcher(planOnly bool) func(context.Context, time.Time) (checkpoint, error) {
	nextTab := 0
	return func(ctx context.Context, _ time.Time) (checkpoint, error) {
		isu, plans, err := s.Plans(ctx)
		if err != nil {
			return checkpoint{}, errSheetPlan
		}
		tabs, err := sheetSelection(isu, plans)
		if err != nil {
			return checkpoint{}, err
		}
		order := make([]sheetTab, 0, len(tabs))
		cells := make(map[digest]cellFingerprint)
		for tab, selected := range tabs {
			order = append(order, tab)
			for _, cell := range selected {
				cells[cell.key] = cellFingerprint{} // requested but not read
			}
		}
		if planOnly {
			// observeCells retains existing values for these keys, dropping only removed choices.
			return checkpoint{Cells: cells}, nil
		}
		slices.SortFunc(order, func(a, b sheetTab) int {
			return cmp.Or(cmp.Compare(a.id, b.id), cmp.Compare(a.gid, b.gid))
		})
		for range min(len(order), tabsPerPoll) {
			if err := ctx.Err(); err != nil {
				return checkpoint{}, err
			}
			tab := order[nextTab%len(order)]
			nextTab = (nextTab + 1) % len(order)
			r, err := s.OpenCSV(ctx, tab.id, tab.gid)
			if err != nil || r == nil {
				if r != nil {
					_ = r.Close()
				}
				continue
			}
			values := readSheetTab(ctx, r, strconv.Itoa(isu), tab, tabs[tab])
			if r.Close() != nil {
				continue
			}
			for key, value := range values {
				cells[key] = cellFingerprint{Hash: value}
			}
		}
		return checkpoint{Cells: cells}, nil
	}
}

// A zero hash means not observed in this poll, never an empty mark. An explicit empty field
// must be seen twice before replacing a non-empty baseline. A short row is not an empty field.
var blankCell = fields("sheet-blank-v1")

type cellFingerprint struct {
	Hash      digest `json:"hash"`
	EmptyHeld bool   `json:"emptyHeld,omitempty"`
	Pending   bool   `json:"pending,omitempty"`
}

// Only the intersection of choices can trigger a change. Keep a pending bit per choice:
// removing the last changed selection before quiet hours end also withdraws its stale hint.
func (old checkpoint) observeCells(next checkpoint) checkpoint {
	for key, current := range next.Cells {
		previous, known := old.Cells[key]
		switch {
		case current.Hash == (digest{}) && !known:
			delete(next.Cells, key)
			continue
		case current.Hash == (digest{}):
			current = previous
		case known && previous.Hash != blankCell && current.Hash == blankCell && !previous.EmptyHeld:
			current = previous
			current.EmptyHeld = true
		case known:
			current.Pending = previous.Pending || current.Hash != previous.Hash
		}
		next.Cells[key] = current
		next.Pending = next.Pending || current.Pending
	}
	return next
}
