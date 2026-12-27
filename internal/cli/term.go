package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"charm.land/huh/v2"
	"charm.land/lipgloss/v2"
	"golang.org/x/term"

	"src.erdely.in/mike/arcane-update/internal/engine"
)

var (
	styleInfo = lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	styleWarn = lipgloss.NewStyle().Foreground(lipgloss.Color("214"))
	styleErr  = lipgloss.NewStyle().Foreground(lipgloss.Color("196"))
	styleOK   = lipgloss.NewStyle().Foreground(lipgloss.Color("82"))
	styleBold = lipgloss.NewStyle().Bold(true)
	styleSpin = lipgloss.NewStyle().Foreground(lipgloss.Color("212"))
)

// termUI is the engine.UI of the command line: messages and spinners on stderr.
type termUI struct {
	out   io.Writer
	tty   bool // stderr is a terminal: animate spinners
	ask   bool // stdin is a terminal: prompts possible
	color bool

	mu       sync.Mutex
	spinning string // title of the running spinner, if any
}

func newTermUI() *termUI {
	tty := term.IsTerminal(int(os.Stderr.Fd()))
	return &termUI{out: os.Stderr, tty: tty, ask: tty && term.IsTerminal(int(os.Stdin.Fd())), color: tty && os.Getenv("NO_COLOR") == ""}
}

func (u *termUI) style(s lipgloss.Style, msg string) string {
	if !u.color {
		return msg
	}
	return s.Render(msg)
}

func (u *termUI) println(msg string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.spinning != "" && u.tty {
		fmt.Fprint(u.out, "\r\033[K")
	}
	fmt.Fprintln(u.out, msg)
}

func (u *termUI) Info(msg string) { u.println(u.style(styleInfo, msg)) }
func (u *termUI) Warn(msg string) { u.println(u.style(styleWarn, "! "+msg)) }
func (u *termUI) Error(msg string) {
	u.println(u.style(styleErr, "✗ "+msg))
}
func (u *termUI) Record(engine.Result) {}

var frames = []string{"⣾", "⣽", "⣻", "⢿", "⡿", "⣟", "⣯", "⣷"}

func (u *termUI) Step(ctx context.Context, title string, fn func(context.Context) error) error {
	if !u.tty {
		fmt.Fprintln(u.out, u.style(styleInfo, "… "+title))
		return fn(ctx)
	}
	u.mu.Lock()
	u.spinning = title
	u.mu.Unlock()
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		t := time.NewTicker(100 * time.Millisecond)
		defer t.Stop()
		for i := 0; ; i++ {
			u.mu.Lock()
			fmt.Fprintf(u.out, "\r\033[K%s %s", u.style(styleSpin, frames[i%len(frames)]), title)
			u.mu.Unlock()
			select {
			case <-done:
				return
			case <-t.C:
			}
		}
	}()
	err := fn(ctx)
	close(done)
	wg.Wait()
	u.mu.Lock()
	u.spinning = ""
	fmt.Fprint(u.out, "\r\033[K")
	u.mu.Unlock()
	return err
}

func (u *termUI) Confirm(ctx context.Context, question string) bool {
	if !u.ask {
		return false
	}
	ok := false
	if err := huh.NewForm(huh.NewGroup(huh.NewConfirm().Title(question).Value(&ok))).
		WithOutput(os.Stderr).RunWithContext(ctx); err != nil {
		return false
	}
	return ok
}
