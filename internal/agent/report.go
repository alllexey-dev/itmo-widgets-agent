package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/backend"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/delivery"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/state"
)

type SessionState int

const (
	SessionNone SessionState = iota
	SessionOK
	SessionClosed
	SessionDamaged
	SessionPending
	SessionPaused
)

// Report is what status shows, read from the files without any network call. It holds no secret.
type Report struct {
	Dir       string       `json:"dir"`
	HasToken  bool         `json:"hasToken"`
	LastPoll  time.Time    `json:"lastPoll"`
	LastError string       `json:"lastError,omitempty"`
	Cursor    int64        `json:"cursor"`
	Session   SessionState `json:"session"`
	Isu       int64        `json:"isu,omitempty"`
	// Refreshed is the last ITMO.ID refresh; Expires is when the session ends at ITMO.ID, whatever the refreshes.
	Refreshed  time.Time `json:"refreshed"`
	Expires    time.Time `json:"expires"`
	SSOExpires time.Time `json:"ssoExpires,omitzero"`
	// Events and Sport are newest first.
	Events []state.EventRecord  `json:"events"`
	Sport  []state.SportAttempt `json:"sport"`
}

func ReadReport(files state.Files) (Report, error) {
	st, err := files.State()
	if err != nil {
		return Report{}, err
	}
	_, tokenErr := files.Token()
	r := Report{Dir: files.Dir, HasToken: tokenErr == nil, LastPoll: st.LastPollAt, LastError: st.LastError,
		Cursor: st.Cursor, Events: slices.Clone(st.Events), Sport: slices.Clone(st.Sport)}
	slices.Reverse(r.Events)
	slices.Reverse(r.Sport)
	switch s, m, ok, err := files.Session(); {
	case errors.Is(err, delivery.ErrUnsettled):
		r.Session = SessionPending
	case err != nil:
		r.Session = SessionDamaged
	case !ok && files.Retained != nil && r.HasToken:
		r.Session = SessionClosed
	case !ok:
		r.Session = SessionNone
	case files.Retained != nil && st.LastError != "":
		r.Session = SessionPaused
	default:
		r.Session, r.Isu, r.Refreshed, r.Expires = SessionOK, s.Isu, s.RefreshedAt, s.ExpiresAt
		if sessionClosed(st, s, m) {
			r.Session = SessionClosed
		} else if s.SSO != nil {
			r.SSOExpires = s.SSO.ExpiresAt
		}
	}
	return r, nil
}

// Online: the last poll succeeded within 2 minutes.
func (r Report) Online(now time.Time) bool {
	return r.LastError == "" && !r.LastPoll.IsZero() && now.Sub(r.LastPoll) <= healthyPoll
}

// EventLabel names a Backend event type for people.
func EventLabel(eventType string) string {
	switch eventType {
	case "SPORT_FREE_SIGN_LESSONS_PAYLOAD":
		return "физкультура: свободное место"
	case "SPORT_AUTO_SIGN_LESSONS_PAYLOAD":
		return "физкультура: автозапись"
	case "FRIENDSHIP_EVENT_PAYLOAD":
		return "друзья"
	}
	return eventType
}

// OutcomeLabel names a state.SportAttempt outcome for people.
func OutcomeLabel(outcome string) string {
	switch outcome {
	case "SIGNED_IN":
		return "записан"
	case "ALREADY_BOOKED":
		return "уже записан"
	case "NO_CAPACITY":
		return "мест нет, ждёт в очереди"
	case "REJECTED":
		return "ИТМО отказал"
	case "RETRY_LATER":
		return "не получилось, повторит сервер"
	}
	return outcome
}

// QueueLabel names a sport queue.
func QueueLabel(queue string) string {
	if queue == "auto" {
		return "автозапись"
	}
	return "своб. место"
}

// Server is what Backend says about this connection, for `status`; Err when it did not answer.
type Server struct {
	Me  backend.ClientMe
	Err error
}

// Server asks Backend about this connection; nil without a token.
func (a *Agent) Server(ctx context.Context) *Server {
	token, err := a.Files.Token()
	if err != nil {
		return nil
	}
	// Short: the installers run status to see whether the agent is paired.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	me, err := a.Backend.WithToken(token).Me(ctx)
	return &Server{Me: me, Err: err}
}

// Status prints the state as plain text: a running agent's live state when there is one, else the files, and what
// Backend says when server is not nil.
func Status(files state.Files, live *Live, server *Server, now time.Time, out io.Writer) error {
	var r Report
	if live != nil {
		r = live.Report
	} else if rr, err := ReadReport(files); err != nil {
		return err
	} else {
		r = rr
	}
	switch {
	case live == nil:
		fmt.Fprintln(out, "Запущен: не отвечает, данные из state.json")
	case live.Running:
		fmt.Fprintf(out, "Запущен: да, с %s (экран: itmo-widgets-agent attach)\n", live.Started.Local().Format("02.01 15:04"))
	case live.Stopped != "":
		fmt.Fprintf(out, "Запущен: да, опрос остановлен: %s\n", live.Stopped)
	default:
		fmt.Fprintln(out, "Запущен: да, опрос не идёт")
	}
	conn := "нет связи"
	if r.Online(now) {
		conn = "на связи"
	}
	session := map[SessionState]string{
		SessionNone:    "нет (выполните pair)",
		SessionClosed:  "закрыта ИТМО (выполните renew)",
		SessionDamaged: "файл повреждён (выполните renew)",
		SessionPending: "проверяем подтверждение нового входа",
		SessionPaused:  "использование входа приостановлено",
	}[r.Session]
	if r.Session == SessionNone && r.HasToken {
		session = "нет (выполните renew)"
	}
	if files.Retained != nil && r.Session == SessionClosed {
		session = "закрыта (выполните unpair, затем pair)"
	}
	if files.Retained != nil && r.Session == SessionDamaged {
		session = "не удалось прочитать вход, проверьте файлы пилота"
	}
	if r.Session == SessionOK {
		session = fmt.Sprintf("есть (ISU %d, обновлена %s", r.Isu, ago(now, r.Refreshed))
		if !r.Expires.IsZero() {
			session += ", действует до " + r.Expires.Local().Format("02.01.2006 15:04")
			if files.Retained == nil {
				session += ", потом renew"
			}
		}
		session += ")"
	}
	fmt.Fprintf(out, "Токен агента: %s\n", map[bool]string{true: "есть", false: "нет"}[r.HasToken])
	fmt.Fprintf(out, "Сервер: %s, последний опрос %s\n", conn, ago(now, r.LastPoll))
	switch {
	case server == nil:
	case server.Err != nil:
		fmt.Fprintf(out, "Сервер сейчас: не ответил (%v)\n", server.Err)
	default:
		var granted []string
		for _, g := range server.Me.Connection.Scopes {
			if g.Granted {
				granted = append(granted, g.Scope.Title)
			}
		}
		fmt.Fprintf(out, "Подключение: агент «%s», ISU %d, доступ: %s\n", server.Me.Connection.Name, server.Me.Isu,
			strings.Join(granted, ", "))
		if slices.Contains(server.Me.Connection.ItmoGrants, backend.RefreshGrantID) {
			fmt.Fprintln(out, "Доступ ИТМО: My ITMO")
		}
		if slices.Contains(server.Me.Connection.ItmoGrants, backend.SSOGrantID) {
			if r.SSOExpires.After(now) {
				fmt.Fprintf(out, "Отдельный вход ITMO.ID (SSO): до %s\n", r.SSOExpires.Local().Format("02.01.2006 15:04"))
			} else {
				fmt.Fprintln(out, "Отдельный вход ITMO.ID (SSO): недоступен")
			}
		}
	}
	fmt.Fprintf(out, "Сессия ИТМО: %s\n", session)
	fmt.Fprintf(out, "Курсор событий: %d\n", r.Cursor)
	if r.LastError != "" {
		fmt.Fprintf(out, "Последняя ошибка: %s\n", r.LastError)
	}
	if r.Dir != "" {
		fmt.Fprintf(out, "Папка: %s\n", r.Dir)
	}
	if len(r.Events) > 0 {
		fmt.Fprintln(out, "\nПоследние события:")
		for _, e := range r.Events {
			fmt.Fprintf(out, "  %s  #%d  %s\n", e.At.Local().Format("02.01 15:04"), e.Seq, EventLabel(e.Type))
		}
	}
	if len(r.Sport) > 0 {
		fmt.Fprintln(out, "\nЗапись на физкультуру:")
		for _, s := range r.Sport {
			fmt.Fprintf(out, "  %s  занятие %d (%s, %s): %s\n", s.At.Local().Format("02.01 15:04"), s.LessonID,
				QueueLabel(s.Queue), s.Start.Local().Format("02.01 15:04"), OutcomeLabel(s.Outcome))
		}
	}
	if live != nil && len(live.Log) > 0 {
		fmt.Fprintln(out, "\nЖурнал:")
		for _, l := range live.Log {
			fmt.Fprintf(out, "  %s\n", l)
		}
	}
	return nil
}

func ago(now, t time.Time) string {
	if t.IsZero() {
		return "никогда"
	}
	return fmt.Sprintf("%s назад", now.Sub(t).Round(time.Second))
}
