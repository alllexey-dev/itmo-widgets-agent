package tui

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/agent"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/backend"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/config"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/pair"
)

// ErrCancelled: the user left the pairing screen.
var ErrCancelled = errors.New("подключение отменено")

// App draws the screens.
type App struct {
	Cfg   config.Config
	Build backend.BuildInfo
	Log   *slog.Logger
	Now   func() time.Time

	scr    *screen
	notice string
}

// Pair is `pair` (or `renew`) on a terminal: the pairing screen until it succeeds or the user quits.
func (a *App) Pair(ctx context.Context, renew bool) (isu int64, err error) {
	if a.scr, err = openScreen(); err != nil {
		return 0, err
	}
	defer a.scr.close()
	return a.pair(ctx, renew)
}

// Run is `run` on a terminal: pairing when there is no token, then the agent with the status screen.
func (a *App) Run(ctx context.Context, loop *agent.Loop) (err error) {
	if a.scr, err = openScreen(); err != nil {
		return err
	}
	defer a.scr.close()
	for ctx.Err() == nil {
		if _, err := loop.Agent.Files.Token(); err != nil {
			if _, err := a.pair(ctx, false); errors.Is(err, ErrCancelled) || ctx.Err() != nil {
				return nil
			} else if err != nil {
				return err
			}
		}
		if again, err := a.status(ctx, loop); !again {
			return err
		}
	}
	return nil
}

func (a *App) header(title string) string {
	return bold("ITMO.Widgets agent") + dim(fmt.Sprintf(" %s · %s", a.Build.Version, a.Cfg.Name)) + "\n" +
		dim(strings.Repeat("─", 60)) + "\n" + bold(title) + "\n"
}

// pairView is the pair.View of the screen; the flow calls it from its own goroutine.
type pairView struct {
	mu      sync.Mutex
	link    string
	expires time.Time
	opened  bool
	isu     int64
	changed chan struct{}
}

func (v *pairView) set(f func()) {
	v.mu.Lock()
	f()
	v.mu.Unlock()
	select {
	case v.changed <- struct{}{}:
	default:
	}
}

func (v *pairView) Link(link string, exp time.Time) error {
	v.set(func() { v.link, v.expires = link, exp })
	return nil
}
func (v *pairView) Opened()          { v.set(func() { v.opened = true }) }
func (v *pairView) Paired(isu int64) { v.set(func() { v.isu = isu }) }

// pair shows the pairing screen; on a failure it offers another try.
func (a *App) pair(ctx context.Context, renew bool) (int64, error) {
	for {
		isu, err := a.pairOnce(ctx, renew)
		if err == nil || errors.Is(err, ErrCancelled) || ctx.Err() != nil {
			return isu, err
		}
		a.scr.draw(a.pairFrame(&pairView{}, renew, err, 0))
		if !a.waitKey(ctx, 'p') {
			return 0, err
		}
	}
}

// waitKey waits for yes (true) or q and the end of ctx (false).
func (a *App) waitKey(ctx context.Context, yes rune) bool {
	for {
		select {
		case <-ctx.Done():
			return false
		case k := <-a.scr.keys:
			if k == yes || k == 'q' {
				return k == yes
			}
		}
	}
}

func (a *App) pairOnce(ctx context.Context, renew bool) (int64, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	v := &pairView{changed: make(chan struct{}, 1)}
	// Own clients: the agent loop may run next to this flow.
	flow := agent.Build(a.Cfg, a.Build, a.Log, a.Now).PairFlow(a.Cfg.Name, a.Build.Version, v)
	done := make(chan error, 1)
	go func() { done <- flow.Pair(ctx, renew) }()
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for frame := 0; ; frame++ {
		a.scr.draw(a.pairFrame(v, renew, nil, frame))
		select {
		case err := <-done:
			v.mu.Lock()
			defer v.mu.Unlock()
			return v.isu, err
		case k := <-a.scr.keys:
			if k == 'q' {
				cancel()
				<-done
				return 0, ErrCancelled
			}
		case <-v.changed:
		case <-tick.C:
		case <-ctx.Done():
			<-done
			return 0, ctx.Err()
		}
	}
}

var spinner = []string{"◐", "◓", "◑", "◒"}

func (a *App) pairFrame(v *pairView, renew bool, failed error, frame int) string {
	v.mu.Lock()
	defer v.mu.Unlock()
	title, where := "Подключение агента", "Профиль -> «Устройства» -> «Подключить устройство»"
	if renew {
		title, where = "Обновление входа в ИТМО", "Профиль -> «Устройства» -> агент -> «Обновить вход»"
	}
	var b strings.Builder
	b.WriteString(a.header(title))
	if a.notice != "" {
		b.WriteString(yellow(a.notice) + "\n")
	}
	b.WriteString("\n")
	switch {
	case failed != nil:
		b.WriteString(red("✗ "+failed.Error()) + "\n\n")
		b.WriteString(dim("[p] ещё раз   [q] выйти"))
		return b.String()
	case v.link == "":
		b.WriteString(spinner[frame%len(spinner)] + " Создаём подключение…\n")
	case v.isu != 0:
		b.WriteString(green(fmt.Sprintf("✓ Подключено (ISU %d)", v.isu)) + "\n")
	case v.opened:
		b.WriteString("Телефон открыл ссылку.\n\n")
		b.WriteString("Подтвердите там подключение и войдите в ИТМО.\n")
		b.WriteString(spinner[frame%len(spinner)] + " Ждём подтверждения…\n")
	default:
		b.WriteString("На телефоне: ITMO.Widgets -> " + where + ",\nотсканируйте QR или вставьте ссылку.\n\n")
		var qr strings.Builder
		if pair.WriteQR(&qr, v.link) == nil {
			b.WriteString(qr.String())
		}
		b.WriteString("\n" + cyan(v.link) + "\n")
		left := "Не пересылайте ссылку."
		if !v.expires.IsZero() {
			if d := v.expires.Sub(a.Now()); d > 0 {
				left += fmt.Sprintf(" Действует ещё %d:%02d.", int(d.Minutes()), int(d.Seconds())%60)
			} else {
				left = "Ссылка истекла, нажмите [q] и подключите заново."
			}
		}
		b.WriteString(dim(left) + "\n\n")
		b.WriteString(spinner[frame%len(spinner)] + " Ждём телефон…\n")
	}
	b.WriteString("\n" + dim("[q] отмена"))
	return b.String()
}

// status runs the agent under the status screen. It returns true to go back to pairing, false to quit; after a 401 it
// stays on an «отключено» screen and quitting returns agent.ErrTokenRevoked (exit code 3).
func (a *App) status(ctx context.Context, loop *agent.Loop) (bool, error) {
	loopCtx, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- loop.Run(loopCtx) }()
	running, confirm := true, false
	var loopErr error
	halt := func() {
		stop()
		if running {
			loopErr, running = <-done, false
		}
	}
	revoked := func() error {
		if errors.Is(loopErr, agent.ErrTokenRevoked) {
			return loopErr
		}
		return nil
	}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		a.scr.draw(a.statusFrame(loop.Live(), confirm, false))
		select {
		case <-ctx.Done():
			halt()
			return false, revoked()
		case loopErr = <-done:
			running = false
			if revoked() != nil && a.Cfg.DevDelivery {
				a.notice = loopErr.Error()
			} else if revoked() != nil {
				a.notice = "Агент отключён на сервере: токен и сессия ИТМО удалены с этой машины."
			}
		case <-tick.C:
		case k := <-a.scr.keys:
			gone := revoked() != nil
			switch {
			case k == 'q':
				halt()
				return false, revoked()
			case (gone || !loop.Live().HasToken) && k == 'p':
				halt()
				a.notice = ""
				return true, nil
			case gone:
			case k == 's' && !confirm && !a.Cfg.DevDelivery:
				a.newSession(ctx)
			case k == 'u' && !confirm:
				confirm = true
			case k == 'y' && confirm:
				halt()
				a.notice, confirm = "Отключаем агент на сервере…", false
				a.scr.draw(a.statusFrame(loop.Live(), confirm, false))
				u, err := loop.Agent.Unpair(ctx)
				if err != nil {
					a.notice = "Не удалось удалить файлы: " + err.Error()
					continue
				}
				a.notice = u.Message()
				return true, nil
			default:
				confirm = false
			}
		}
	}
}

// newSession is [s], `renew` on the screen: the agent loop picks up the new session.json.
func (a *App) newSession(ctx context.Context) {
	a.notice = ""
	if _, err := a.pair(ctx, true); err == nil {
		a.notice = "Вход в ИТМО обновлён."
	}
}

// statusFrame draws l; attached is the attach screen, where [q] leaves the agent running.
func (a *App) statusFrame(l agent.Live, confirm, attached bool) string {
	now := a.Now()
	r := l.Report
	var b strings.Builder
	b.WriteString(bold("ITMO.Widgets agent") + dim(fmt.Sprintf(" %s · %s", l.Version, l.Name)) + "\n" +
		dim(strings.Repeat("─", 60)) + "\n" + bold("Состояние") + "\n")
	if a.notice != "" {
		b.WriteString(yellow(a.notice) + "\n")
	}
	b.WriteString("\n")
	if l.ReadError != "" {
		b.WriteString(red("state.json не читается: "+l.ReadError) + "\n")
	}
	conn := green("● на связи")
	switch {
	case l.Revoked:
		conn = red("● отключено") + dim(": сервер отозвал подключение")
	case !l.Running && l.Stopped != "":
		conn = red("● остановлен: " + l.Stopped)
	case !l.Running:
		conn = dim("● остановлен")
	case !r.HasToken:
		conn = yellow("● ждёт подключения (pair)")
	case r.LastError != "":
		conn = red("● нет связи") + dim(": "+r.LastError)
	case r.LastPoll.Before(l.Started) || !r.Online(now):
		conn = yellow("● подключаемся…")
	}
	row(&b, "Сервер", conn)
	switch {
	case !r.HasToken:
		row(&b, "Сессия ИТМО", dim("нет"))
	case r.Session == agent.SessionOK:
		s := green("действует")
		if !r.Expires.IsZero() {
			s += fmt.Sprintf(" до %s (ещё %s)", r.Expires.Local().Format("02.01 15:04"), days(r.Expires.Sub(now)))
		}
		row(&b, "Сессия ИТМО", s+dim(fmt.Sprintf(", ISU %d, обновлена %s", r.Isu, ago(now, r.Refreshed))))
	case r.Session == agent.SessionPending:
		row(&b, "Сессия ИТМО", yellow("проверяем подтверждение нового входа"))
	case r.Session == agent.SessionPaused:
		row(&b, "Сессия ИТМО", yellow("использование входа приостановлено"))
	case r.Session == agent.SessionDamaged && a.Cfg.DevDelivery:
		row(&b, "Сессия ИТМО", red("не удалось прочитать вход, проверьте файлы пилота"))
	case r.Session == agent.SessionClosed && a.Cfg.DevDelivery:
		row(&b, "Сессия ИТМО", red("закрыта")+" - выполните unpair, затем pair")
	case r.Session == agent.SessionClosed:
		row(&b, "Сессия ИТМО", red("закрыта ИТМО")+" - нажмите [s]")
	case r.Session == agent.SessionDamaged:
		row(&b, "Сессия ИТМО", red("файл повреждён")+" - нажмите [s]")
	default:
		row(&b, "Сессия ИТМО", yellow("нет")+" - нажмите [s]")
	}
	row(&b, "Последний опрос", ago(now, r.LastPoll))

	b.WriteString("\n" + bold("Последние события") + "\n")
	if len(r.Events) == 0 {
		b.WriteString(dim("  пока нет") + "\n")
	}
	for _, e := range r.Events[:min(len(r.Events), 5)] {
		fmt.Fprintf(&b, "  %s  %s\n", dim(e.At.Local().Format("02.01 15:04")), agent.EventLabel(e.Type))
	}
	b.WriteString("\n" + bold("Запись на физкультуру") + "\n")
	if len(r.Sport) == 0 {
		b.WriteString(dim("  попыток пока не было") + "\n")
	}
	for _, s := range r.Sport[:min(len(r.Sport), 5)] {
		label := agent.OutcomeLabel(s.Outcome)
		switch s.Outcome {
		case "SIGNED_IN", "ALREADY_BOOKED":
			label = green(label)
		case "REJECTED":
			label = red(label)
		default:
			label = yellow(label)
		}
		fmt.Fprintf(&b, "  %s  занятие %s, %s  %s\n", dim(s.At.Local().Format("02.01 15:04")),
			s.Start.Local().Format("02.01 15:04"), agent.QueueLabel(s.Queue), label)
	}
	if lines := l.Log[max(0, len(l.Log)-4):]; len(lines) > 0 {
		b.WriteString("\n" + bold("Журнал") + "\n")
		for _, l := range lines {
			b.WriteString(dim("  "+cut(l, 100)) + "\n")
		}
	}
	b.WriteString("\n")
	quit := "[q] выйти"
	if attached {
		quit = "[q] закрыть экран, агент продолжит работу"
	}
	switch {
	case l.Revoked && attached:
		b.WriteString(dim(quit))
	case l.Revoked:
		b.WriteString(dim("[p] подключить заново   " + quit))
	case !r.HasToken:
		b.WriteString(dim("[p] подключить   " + quit))
	case confirm:
		b.WriteString(yellow("Отключить агент? Его вход в ИТМО завершится, сервер отзовёт подключение, токен и сессия будут удалены с этой машины.") + "\n" +
			dim("[y] да   любая клавиша - нет"))
	case a.Cfg.DevDelivery:
		b.WriteString(dim("[u] отключить   " + quit))
	default:
		b.WriteString(dim("[s] обновить вход в ИТМО   [u] отключить   " + quit))
	}
	return b.String()
}

func row(b *strings.Builder, name, value string) {
	b.WriteString(name + strings.Repeat(" ", max(1, 18-utf8.RuneCountInString(name))) + value + "\n")
}

func ago(now, t time.Time) string {
	if t.IsZero() {
		return "никогда"
	}
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%d с назад", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%d мин назад", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d ч назад", int(d.Hours()))
	}
	return days(d) + " назад"
}

func days(d time.Duration) string {
	if d < 24*time.Hour {
		return fmt.Sprintf("%d ч", max(0, int(d.Hours())))
	}
	return fmt.Sprintf("%d дн.", int(d.Hours()/24))
}

func cut(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}
