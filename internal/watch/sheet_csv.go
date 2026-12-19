package watch

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxCSV      = 5 << 20
	headerDepth = 6
	maxOddKeys  = 2
)

// Limit both the response and the number of fields before encoding/csv allocates a record.
// Five MiB of commas must not turn into millions of strings. The CSV parser still validates
// quoting; pairs of escaped quotes leave this guard in the same state.
type csvInput struct {
	ctx     context.Context
	limited io.LimitedReader
	quoted  bool
	commas  int
}

var errSheetCSV = errors.New("invalid or oversized sheet CSV")

func (in *csvInput) Read(p []byte) (int, error) {
	if err := in.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := in.limited.Read(p)
	if in.limited.N == 0 {
		return 0, errSheetCSV
	}
	for _, b := range p[:n] {
		switch b {
		case 0:
			return 0, errSheetCSV
		case '"':
			in.quoted = !in.quoted
		case '\n':
			if !in.quoted {
				in.commas = 0
			}
		case ',':
			if !in.quoted {
				in.commas++
				if in.commas >= maxColumns {
					return 0, errSheetCSV
				}
			}
		}
	}
	return n, err
}

// Like SheetIdentity, require exactly one row containing the owner's ISU anywhere and
// exactly one ISU-like field in that row. Never accept a partially consumed response.
func readSheetTab(ctx context.Context, r io.Reader, owner string, tab sheetTab, selected []selectedCell) map[digest]digest {
	input := &csvInput{ctx: ctx, limited: io.LimitedReader{R: r, N: maxCSV + 1}}
	buffer := bufio.NewReader(input)
	prefix, err := buffer.Peek(3)
	if err != nil && err != io.EOF {
		return nil
	}
	if bytes.Equal(prefix, []byte("\ufeff")) {
		_, _ = buffer.Discard(3)
	}
	reader := csv.NewReader(buffer)
	reader.FieldsPerRecord = -1
	reader.ReuseRecord = true
	var scan tabScan
	nextLine := 1
	for {
		row, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil || len(row) > maxColumns || ctx.Err() != nil {
			return nil
		}
		line, _ := reader.FieldPos(0)
		// encoding/csv skips empty lines; they still count in the phone's six-row header.
		if scan.own == nil {
			for range min(line-nextLine, headerDepth) {
				scan.previous.push("")
			}
		}
		nextLine = line + 1
		for _, field := range row {
			if !utf8.ValidString(field) {
				return nil
			}
			nextLine += strings.Count(field, "\n")
		}
		if !scan.accept(row, owner) {
			return nil
		}
	}
	if scan.own == nil || input.limited.N == 0 || ctx.Err() != nil {
		return nil
	}
	return scan.values(tab, selected)
}

// The key column is not part of a plan and may have moved. Track the start of the active
// ISU block in each candidate column, equivalent to walking up from the owner as in
// SheetHeaders.firstDataRow. Each block keeps references to six prior records, not a grid.
// NUL is rejected by csvInput, so it can pack a record without retaining a slice per cell.
type headerRows [headerDepth]string

func (h *headerRows) push(row string) {
	copy(h[:], h[1:])
	h[len(h)-1] = row
}

type studentBlock struct {
	header headerRows
	odd    int
}

type tabScan struct {
	width    int
	started  bool
	blocks   map[int]*studentBlock
	previous headerRows
	key      int
	own      []string
}

func (s *tabScan) accept(row []string, owner string) bool {
	s.width = max(s.width, len(row))
	if s.blocks == nil && s.own == nil {
		s.blocks = make(map[int]*studentBlock)
	}
	keys, match := 0, -1
	for column, field := range row {
		if strings.TrimSpace(field) == "" {
			continue
		}
		if !s.started {
			if strings.HasPrefix(strings.TrimSpace(field), "<") {
				return false // HTML instead of a public CSV export
			}
			s.started = true
		}
		id := isuDigits(field)
		if id == owner {
			if s.own != nil {
				return false
			}
			match = column
		}
		if s.own != nil {
			continue
		}
		block := s.blocks[column]
		if id != "" {
			keys++
			if block == nil {
				s.blocks[column] = &studentBlock{header: s.previous}
			} else {
				block.odd = 0
			}
		} else if block != nil {
			block.odd++
			if block.odd > maxOddKeys || peopleTitle(field) {
				delete(s.blocks, column)
			}
		}
	}
	if match >= 0 {
		if keys != 1 {
			return false
		}
		s.key, s.own = match, append([]string(nil), row...)
		s.previous = s.blocks[match].header
		s.blocks = nil
	} else if s.own == nil {
		s.previous.push(strings.Join(row, "\x00"))
	}
	return true
}

func isuDigits(text string) string {
	var digits [8]byte
	n := 0
	for _, r := range text {
		if unicode.IsSpace(r) {
			continue
		}
		if r < '0' || r > '9' || n == len(digits) {
			return ""
		}
		digits[n] = byte(r)
		n++
	}
	if n < 4 {
		return ""
	}
	return string(digits[:n])
}

// SheetText.compact and normalize. In particular, "А. Б." and "А.Б." name the same column.
func compactSheet(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

func normalizeSheet(text string) string {
	text = strings.ToLower(compactSheet(text))
	text = strings.ReplaceAll(text, "ё", "е")
	return strings.ReplaceAll(text, ". ", ".")
}

func peopleTitle(text string) bool {
	text = normalizeSheet(text)
	words := strings.FieldsFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && r != '∑'
	})
	for _, word := range words {
		switch word {
		case "фио", "студент", "студента", "студенты", "фамилия", "имя", "отчество", "name", "student", "students",
			"итого", "всего", "среднее", "средний", "total", "average", "people":
			return true
		}
	}
	letters := strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) {
			return r
		}
		return -1
	}, text)
	return strings.HasPrefix(letters, "фио")
}

func (s *tabScan) values(tab sheetTab, selected []selectedCell) map[digest]digest {
	columns := s.previous.columns(tab, s.key, s.width)
	byColumn := make(map[int]digest)
	values := make(map[digest]digest)
	for _, cell := range selected {
		col, found := columns[cell.header]
		if !found || col < 0 || col == s.key || col >= len(s.own) {
			continue
		}
		if _, seen := byColumn[col]; !seen {
			value := compactSheet(s.own[col])
			if value == "" {
				byColumn[col] = blankCell
			} else {
				byColumn[col] = fields("sheet-value-v1", cell.header, value)
			}
		}
		values[cell.key] = byColumn[col]
	}
	return values
}

// SheetHeaders.paths: omit a title with only one nonblank cell at or before the key.
// An upper merged title spans right until the next title here or above, never on the
// last header row. Adjacent repeated segments collapse before normalization.
func (h headerRows) columns(tab sheetTab, key, width int) map[string]int {
	var rows [][]string
	for _, record := range h {
		row := strings.Split(record, "\x00")
		filled, last := 0, 0
		for i, text := range row {
			row[i] = compactSheet(text)
			if row[i] != "" {
				filled++
				last = i
			}
		}
		if filled == 1 && last <= key {
			continue
		}
		rows = append(rows, row)
	}
	var spans [headerDepth]string
	result := make(map[string]int)
	budget := maxCSV // bound the expansion of a very long merged label
	for col := range width {
		var path []string
		upperStarts := false
		for level, row := range rows {
			if col < len(row) && row[col] != "" {
				spans[level] = row[col]
				upperStarts = true
			} else if upperStarts || level == len(rows)-1 {
				spans[level] = ""
			}
			segment := spans[level]
			if segment != "" && (len(path) == 0 || path[len(path)-1] != segment) {
				budget -= len(segment)
				if budget < 0 {
					return nil
				}
				path = append(path, segment)
			}
		}
		if len(path) == 0 {
			continue
		}
		text := normalizeSheet(strings.Join(path, " \u00b7 "))
		hash := sha256.Sum256([]byte("sheet-column-v1\x00" + tab.id + "\x00" + number(tab.gid) + "\x00" + text))
		id := hex.EncodeToString(hash[:])
		if _, duplicate := result[id]; duplicate {
			result[id] = -1
		} else {
			result[id] = col
		}
	}
	return result
}
