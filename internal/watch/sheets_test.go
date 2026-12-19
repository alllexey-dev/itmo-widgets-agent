package watch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"
)

// The first column selector is the independent vector in the app's SheetProjectionTest.
const (
	testSheet   = "test_sheet-ID_1234567890"
	scoreHeader = "7ff7fc9b628221a3382cc4182e75e05dac7d0c37bdd100101986b601b6522379"
	otherHeader = "e8fa7ecfc0eeee2c4e1acb7f5ca613a807837a9d672deedf4cdf677edc21b2aa"
	scoreCSV    = "ИСУ,Итог зачет,Другая\n123 456,71,21"
)

var (
	scoreCell = SheetCell{42, 1, scoreHeader}
	otherCell = SheetCell{42, 2, otherHeader}
)

func choices(cells ...SheetCell) []SheetPlan {
	return []SheetPlan{{SheetID: testSheet, Cells: cells}}
}

type sheetFixture struct {
	plans   []SheetPlan
	body    string
	planErr error
	owner   int
	reads   int
	current atomic.Pointer[fixtureReply]
}

type fixtureReply struct {
	plans   []SheetPlan
	body    string
	planErr error
	owner   int
}

// Publish a single immutable reply to the watcher goroutine before moving its clock.
func (f *sheetFixture) publish() {
	f.current.Store(&fixtureReply{f.plans, f.body, f.planErr, f.owner})
}

func (f *sheetFixture) tick(d time.Duration) {
	f.publish()
	advance(d)
}

func (f *sheetFixture) source() Sources {
	f.publish()
	return Sources{Sheets: &SheetSource{
		Plans: func(context.Context) (int, []SheetPlan, error) {
			reply := f.current.Load()
			return reply.owner, reply.plans, reply.planErr
		},
		OpenCSV: func(_ context.Context, id string, gid int64) (io.ReadCloser, error) {
			f.reads++
			if id != testSheet || gid != 42 {
				return nil, errors.New("unexpected tab")
			}
			return io.NopCloser(strings.NewReader(f.current.Load().body)), nil
		},
	}}
}

func TestSheetsCompareOnlyOneConfirmedOwnCellAfterColumnAndRowMoves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := sheetFixture{plans: choices(scoreCell), body: scoreCSV, owner: 123456}
		sent := make(outbox, 8)
		w := watcher(midday, f.source(), sent.send, nil)
		defer startLoop(t, w, Sheets)()
		if len(w.Snapshot()[Sheets].Cells) != 1 || len(sent) != 0 {
			t.Fatal("phone header vector did not establish a baseline")
		}
		f.body = "\ufeff\"Course title\",,\r\nДругая,ИСУ,\" ИТОГ\u00a0  зачёт \"\r\n" +
			"31,234567,99\r\n,note,\r\n,,\r\n,note,\r\n\"Private,\r\n text\",123\u00a0456,71\r\n\r\n42,345678,82"
		f.tick(pollInterval)
		if len(sent) != 0 {
			t.Fatal("a moved column, another person's score or an unselected cell triggered a hint")
		}
		f.body = strings.Replace(f.body, ",71", ",72", 1)
		f.tick(pollInterval)
		sent.expect(t, Sheets)
		f.tick(pollInterval)
		if len(sent) != 0 {
			t.Fatal("repeated hint")
		}
	})
}

func TestSheetsMergedHeadersAndDuplicateLabels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Adjacent identical levels collapse. The first header spans both score columns.
		cell := SheetCell{42, 2, "3801189c51e37689683e8f62dcdce0b06891f1da5517010db80d3b170638ded0"}
		header := "Title,,\n,Баллы,\n,Баллы,\nФ.И.О.,Итог,Л. Р. 1\n"
		f := sheetFixture{plans: choices(cell), body: header + "123456,3,7", owner: 123456}
		sent := make(outbox, 8)
		w := watcher(midday, f.source(), sent.send, nil)
		defer startLoop(t, w, Sheets)()
		if len(w.Snapshot()[Sheets].Cells) != 1 {
			t.Fatal("merged header did not resolve")
		}
		f.body = strings.Replace(header, "Итог", "л.р.1", 1) + "123456,4,8"
		f.tick(pollInterval)
		f.body = header + "123456,4,7"
		f.tick(pollInterval)
		if len(sent) != 0 {
			t.Fatal("ambiguous path changed the baseline")
		}
		f.body = header + "123456,4,8"
		f.tick(pollInterval)
		sent.expect(t, Sheets)
	})
}

func TestSheetsIncompleteTabCannotReplaceABaseline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := sheetFixture{plans: choices(scoreCell), body: scoreCSV, owner: 123456}
		sent := make(outbox, 16)
		w := watcher(midday, f.source(), sent.send, nil)
		defer startLoop(t, w, Sheets)()
		before := w.Snapshot()[Sheets].Cells
		changed := "ИСУ,Итог зачет\n123456,82"
		for i, body := range []string{
			"", "ИСУ,Итог зачет\n234567,82", "ИСУ,Итог зачет\n123456", "ИСУ,Other\n123456,82",
			"ИСУ,Итог зачет\n123456,234567", "ИСУ,Итог зачет\n123456,123456",
			changed + "\n123456,98", changed + "\n\"bad", changed + "\ninvalid\x00", changed + "\ninvalid\xff",
			"\ufeff  <!doctype html>\n" + changed, "<html>\n" + changed + "\n</html>",
			"ИСУ,Итог зачет,ИТОГ ЗАЧЁТ\n123456,82,92",
			"Итог зачет,Other\n123456,82", "ИСУ,Итог зачет" + strings.Repeat("\n", 7) + "123456,82",
			changed + "\n" + strings.Repeat(",", maxColumns),
		} {
			f.body = body
			f.tick(pollInterval)
			if len(sent) != 0 || !maps.Equal(before, w.Snapshot()[Sheets].Cells) {
				t.Fatalf("invalid input %d changed the baseline", i)
			}
		}
		f.body = changed
		f.tick(pollInterval)
		sent.expect(t, Sheets)
		f.body = "ИСУ,Итог зачет\n123456,"
		f.tick(pollInterval)
		if len(sent) != 0 {
			t.Fatal("first empty score was not held")
		}
		f.tick(pollInterval)
		sent.expect(t, Sheets)
	})
}

func TestSheetsNewChangedAndRemovedChoicesAreSilent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := sheetFixture{plans: choices(scoreCell), body: scoreCSV, owner: 123456}
		sent := make(outbox, 8)
		w := watcher(midday, f.source(), sent.send, nil)
		defer startLoop(t, w, Sheets)()
		f.plans = choices(otherCell, scoreCell, scoreCell)
		f.body = strings.Replace(scoreCSV, ",21", ",22", 1)
		f.tick(pollInterval)
		if f.reads != 2 || len(w.Snapshot()[Sheets].Cells) != 2 || len(sent) != 0 {
			t.Fatal("duplicate reads or false hint on plan extension")
		}
		// Changing just the saved column in one selector makes it a new choice.
		moved := scoreCell
		moved.Column = 5
		f.plans = choices(moved, otherCell)
		f.body = strings.Replace(f.body, ",71", ",99", 1)
		f.tick(pollInterval)
		if len(sent) != 0 {
			t.Fatal("a changed selector inherited the previous baseline")
		}
		f.plans = choices(otherCell)
		f.body = strings.Replace(f.body, ",22", ",23", 1)
		f.tick(pollInterval)
		sent.expect(t, Sheets)
		f.plans = []SheetPlan{}
		f.tick(pollInterval)
		if len(sent) != 0 || len(w.Snapshot()[Sheets].Cells) != 0 || f.reads != 4 {
			t.Fatal("removal read the sheet, retained state or sent a signal")
		}
		f.plans = choices(otherCell)
		f.body = scoreCSV
		f.tick(pollInterval)
		f.owner = 234567
		f.body = scoreCSV + "\n234567,77,18"
		f.tick(pollInterval)
		if len(sent) != 0 {
			t.Fatal("a replacement configuration or account inherited a baseline")
		}
	})
}

func TestSheetsBadPlansAreNotRemovals(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := sheetFixture{plans: choices(scoreCell), body: scoreCSV, owner: 123456}
		sent := make(outbox, 8)
		w := watcher(midday, f.source(), sent.send, nil)
		defer startLoop(t, w, Sheets)()
		f.plans = []SheetPlan{}
		f.planErr = errors.New("private upstream error")
		f.tick(pollInterval)
		f.planErr = nil
		for _, invalid := range [][]SheetPlan{
			nil, choices(), {{SheetID: "https://invalid.test/", Cells: []SheetCell{scoreCell}}},
			choices(SheetCell{-1, 1, scoreHeader}), choices(SheetCell{42, maxColumns, scoreHeader}),
			choices(SheetCell{42, 1, strings.ToUpper(scoreHeader)}), choices(scoreCell, SheetCell{42, 2, "private"}),
			make([]SheetPlan, maxSheetPlans+1), choices(make([]SheetCell, maxSheetCells+1)...),
		} {
			f.plans = invalid
			f.tick(pollInterval)
		}
		f.plans = choices(scoreCell)
		f.owner = 0
		f.tick(pollInterval)
		if f.reads != 1 || len(w.Snapshot()[Sheets].Cells) != 1 {
			t.Fatal("invalid input reached the reader or discarded a baseline")
		}
		f.owner = 123456
		f.body = strings.Replace(scoreCSV, ",71", ",73", 1)
		f.tick(pollInterval)
		sent.expect(t, Sheets)
	})
}

func TestSheetsSnapshotContainsOnlyFingerprintsAndPendingState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := sheetFixture{plans: choices(scoreCell), body: scoreCSV, owner: 123456}
		first := watcher(midday, f.source(), func(context.Context, []Kind) error { return errors.New("unavailable") }, nil)
		stop := startLoop(t, first, Sheets)
		f.body = strings.Replace(scoreCSV, "71", "private-value", 1)
		f.tick(pollInterval)
		stop()
		synctest.Wait()
		state := first.Snapshot()
		data, err := json.Marshal(state)
		if err != nil || !state[Sheets].Pending {
			t.Fatal("missing restart state")
		}
		for _, private := range []string{testSheet, scoreHeader, "123456", "private", "Итог", "column", "gid", "header", "sheetId"} {
			if bytes.Contains(data, []byte(private)) {
				t.Fatal("raw sheet data in snapshot")
			}
		}
		var restored State
		if err := json.Unmarshal(data, &restored); err != nil {
			t.Fatal(err)
		}
		clear(state[Sheets].Cells)
		if len(first.Snapshot()[Sheets].Cells) != 1 {
			t.Fatal("snapshot aliased live cells")
		}
		sent := make(outbox, 8)
		w := watcher(midday, f.source(), sent.send, restored)
		clear(restored[Sheets].Cells)
		defer startLoop(t, w, Sheets)()
		sent.expect(t, Sheets)
		f.tick(pollInterval)
		if len(sent) != 0 || w.Snapshot()[Sheets].Pending {
			t.Fatal("a successful retry remained pending")
		}
	})
}

func TestSheetsRemovedChoiceWithdrawsNightHint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := sheetFixture{plans: choices(scoreCell, otherCell), body: scoreCSV, owner: 123456}
		sent := make(outbox, 8)
		w := watcher(at(5, 48), f.source(), sent.send, nil)
		defer startLoop(t, w, Sheets)()
		f.body = strings.Replace(scoreCSV, ",71", ",73", 1)
		f.tick(pollInterval)
		if !w.Snapshot()[Sheets].Pending || len(sent) != 0 {
			t.Fatal("night hint not held")
		}
		f.plans = choices(otherCell)
		f.tick(7 * time.Minute)
		if len(sent) != 0 || w.Snapshot()[Sheets].Pending {
			t.Fatal("removed cell sent a stale morning hint")
		}
	})
}

type csvReply struct {
	io.Reader
	closeErr error
	closed   bool
}

func (r *csvReply) Close() error {
	r.closed = true
	return r.closeErr
}

func TestSheetsStreamLimitAndLateErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := sheetFixture{plans: choices(scoreCell), owner: 123456}
		src := f.source()
		body := scoreCSV + "\n"
		exact := body + strings.Repeat("x", maxCSV-len(body))
		changed := strings.Replace(body, "71", "72", 1)
		oversize := strings.NewReader(changed + strings.Repeat("x", maxCSV+32))
		replies := []*csvReply{
			{Reader: strings.NewReader(exact)},
			{Reader: oversize},
			{Reader: io.MultiReader(strings.NewReader(changed), iotest.ErrReader(io.ErrUnexpectedEOF))},
			{Reader: strings.NewReader(changed), closeErr: io.ErrUnexpectedEOF},
			{Reader: iotest.OneByteReader(strings.NewReader(changed))},
		}
		i := 0
		src.Sheets.OpenCSV = func(context.Context, string, int64) (io.ReadCloser, error) {
			i++
			return replies[i-1], nil
		}
		sent := make(outbox, 8)
		w := watcher(midday, src, sent.send, nil)
		defer startLoop(t, w, Sheets)()
		if len(w.Snapshot()[Sheets].Cells) != 1 {
			t.Fatal("exactly five MiB should be accepted")
		}
		f.tick(3 * pollInterval)
		if len(sent) != 0 || oversize.Len() != len(changed)+31 {
			t.Fatal("invalid response changed the selection or read past the sentinel byte")
		}
		f.tick(pollInterval)
		sent.expect(t, Sheets)
		for _, r := range replies {
			if !r.closed {
				t.Fatal("reader not closed")
			}
		}
	})
}

func TestSheetsRotateBoundedTabReadsAndKeepUnsampledCells(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cells []SheetCell
		for gid := range int64(tabsPerPoll + 2) {
			hash := sha256.Sum256([]byte("sheet-column-v1\x00" + testSheet + "\x00" + number(gid) + "\x00итог зачет"))
			cells = append(cells, SheetCell{gid, 1, hex.EncodeToString(hash[:])})
		}
		f := sheetFixture{plans: choices(cells...), owner: 123456}
		src := f.source()
		var reads []int64
		src.Sheets.OpenCSV = func(_ context.Context, _ string, gid int64) (io.ReadCloser, error) {
			reads = append(reads, gid)
			body := scoreCSV
			if gid == 3 && len(reads) > 4 {
				body = strings.Replace(body, ",71", ",74", 1)
			}
			if gid == 1 && len(reads) > 4 {
				return nil, io.ErrUnexpectedEOF
			}
			return io.NopCloser(strings.NewReader(body)), nil
		}
		sent := make(outbox, 8)
		w := watcher(midday, src, sent.send, nil)
		defer startLoop(t, w, Sheets)()
		slices.Reverse(cells)
		f.tick(pollInterval)
		if !slices.Equal(reads, []int64{0, 1, 2, 3, 4, 5, 0, 1}) || len(w.Snapshot()[Sheets].Cells) != 6 || len(sent) != 0 {
			t.Fatal("rotation lost selections, duplicated reads or treated a new tab as a change")
		}
		f.tick(pollInterval)
		sent.expect(t, Sheets)
	})
}

func TestSheetsRevocationCancelsReadAndDoesNotRestoreTheSelection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := sheetFixture{plans: choices(scoreCell), body: scoreCSV, owner: 123456}
		src := f.source()
		blocked := make(chan struct{})
		reply := &csvReply{Reader: strings.NewReader(strings.Replace(scoreCSV, "71", "82", 1))}
		read := src.Sheets.OpenCSV
		var calls atomic.Int32
		src.Sheets.OpenCSV = func(ctx context.Context, id string, gid int64) (io.ReadCloser, error) {
			if calls.Add(1) == 2 {
				<-ctx.Done()
				<-blocked
				return reply, nil
			}
			return read(ctx, id, gid)
		}
		sent := make(outbox, 8)
		w := watcher(midday, src, sent.send, nil)
		defer startLoop(t, w)()
		f.tick(pollInterval)
		if calls.Load() != 0 {
			t.Fatal("CSV read without permission")
		}
		w.SetEnabled(Sheets)
		synctest.Wait()
		f.tick(pollInterval)
		w.SetEnabled()
		close(blocked)
		synctest.Wait()
		if !reply.closed || len(w.Snapshot()) != 0 || len(sent) != 0 {
			t.Fatal("revocation retained an open stream, state or pending hint")
		}
	})
}

func TestSheetsChangedPlanBeforeSixWithdrawsHintBetweenPolls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := sheetFixture{plans: choices(scoreCell), body: scoreCSV, owner: 123456}
		sent := make(outbox, 8)
		w := watcher(at(5, 53), f.source(), sent.send, nil)
		defer startLoop(t, w, Sheets)()
		f.body = strings.Replace(scoreCSV, ",71", ",73", 1)
		f.tick(pollInterval) // 05:58: a pending change; the next CSV poll is at 06:03.
		if !w.Snapshot()[Sheets].Pending || len(sent) != 0 {
			t.Fatal("night hint not held")
		}
		f.plans = choices(otherCell)
		f.tick(2 * time.Minute)
		if len(sent) != 0 || w.Snapshot()[Sheets].Pending || f.reads != 2 {
			t.Fatal("changed selector reached the morning signal or triggered an extra CSV read")
		}
		f.tick(3 * time.Minute)
		if len(sent) != 0 || f.reads != 3 {
			t.Fatal("new choice did not start silently on its original poll")
		}
		f.body = strings.Replace(f.body, ",21", ",29", 1)
		f.tick(pollInterval)
		sent.expect(t, Sheets)
	})
}

func TestSheetsDeletedAfterFailedSignalIsNotRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := sheetFixture{plans: choices(scoreCell), body: scoreCSV, owner: 123456}
		var attempts int
		w := watcher(midday, f.source(), func(context.Context, []Kind) error {
			attempts++
			return errors.New("offline")
		}, nil)
		defer startLoop(t, w, Sheets)()
		f.body = strings.Replace(scoreCSV, ",71", ",73", 1)
		f.tick(pollInterval)
		if attempts != 1 || !w.Snapshot()[Sheets].Pending {
			t.Fatal("first attempt was not retained")
		}
		f.plans = []SheetPlan{}
		f.tick(retryInterval)
		if attempts != 1 || w.Snapshot()[Sheets].Pending || f.reads != 2 {
			t.Fatal("removed sheet was retried")
		}
	})
}

func TestSheetsMissingPlanDefersOnlyTheSheetHint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := sheetFixture{plans: choices(scoreCell), body: scoreCSV, owner: 123456}
		sources := f.source()
		score := answers(1.0, 2.0)
		sources.Marks = func(context.Context, int, int) ([]Mark, error) {
			return []Mark{{CurrentScore: score()}}, nil
		}
		sent := make(outbox, 8)
		w := watcher(at(5, 53), sources, sent.send, nil)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			if err := w.RunGranted(ctx, func(context.Context) ([]Kind, error) { return []Kind{Marks, Sheets}, nil }); err != nil {
				t.Errorf("run: %v", err)
			}
		}()
		synctest.Wait()
		f.body = strings.Replace(scoreCSV, ",71", ",73", 1)
		f.tick(pollInterval)
		f.planErr = errors.New("unavailable")
		f.tick(2 * time.Minute)
		sent.expect(t, Marks)
		if !w.Snapshot()[Sheets].Pending || f.reads != 2 {
			t.Fatal("missing plan lost a hint or read a tab")
		}
		f.planErr = nil
		f.tick(retryInterval)
		sent.expect(t, Sheets)
		if w.Snapshot()[Sheets].Pending || f.reads != 2 {
			t.Fatal("retry did not use only the current plan")
		}
	})
}
