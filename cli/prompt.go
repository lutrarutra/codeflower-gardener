package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/term"
)

// errStopped is returned when the user leaves a menu with Ctrl-C, Esc or q.
var errStopped = errors.New("stopped")

// prompter asks the questions of init: lines of text, hidden secrets and
// menus. When both its input and its output are the terminal, menus are
// picked with the arrow keys; otherwise (a script, a test) they are numbered
// lists answered with a line.
type prompter struct {
	in  *bufio.Reader
	out io.Writer
	// fd is the terminal's file descriptor, or -1 when input or output is not
	// a terminal.
	fd int
}

func newPrompter(stdin io.Reader, out io.Writer) *prompter {
	p := &prompter{in: bufio.NewReader(stdin), out: out, fd: -1}
	in, inFile := stdin.(*os.File)
	output, outFile := out.(*os.File)
	if inFile && outFile && term.IsTerminal(int(in.Fd())) && term.IsTerminal(int(output.Fd())) {
		p.fd = int(in.Fd())
	}
	return p
}

// ask reads a line, or returns fallback for an empty one.
func (p *prompter) ask(question, fallback string) string {
	fmt.Fprintf(p.out, "%s", question)
	if fallback != "" {
		fmt.Fprintf(p.out, " [%s]", fallback)
	}
	fmt.Fprint(p.out, ": ")
	line, _ := p.in.ReadString('\n')
	if line = strings.TrimSpace(line); line == "" {
		return fallback
	}
	return line
}

// secret reads a line without echoing it on a terminal.
func (p *prompter) secret(question string) (string, error) {
	fmt.Fprintf(p.out, "%s (hidden): ", question)
	if p.fd >= 0 {
		data, err := term.ReadPassword(p.fd)
		fmt.Fprintln(p.out)
		return strings.TrimSpace(string(data)), err
	}
	line, _ := p.in.ReadString('\n')
	return strings.TrimSpace(line), nil
}

// option is one entry of a menu. Key is what a typed answer may name it by,
// besides its number and its label.
type option struct {
	Key, Label, Detail string
}

// choose asks for one of options, starting at fallback, and returns its index.
func (p *prompter) choose(title string, options []option, fallback int) (int, error) {
	if p.fd >= 0 {
		if state, err := term.MakeRaw(p.fd); err == nil {
			defer term.Restore(p.fd, state)
			return p.menu(title, options, fallback)
		}
	}
	fmt.Fprintln(p.out, title)
	for i, o := range options {
		fmt.Fprintf(p.out, "  %d. %s", i+1, o.Label)
		if o.Detail != "" {
			fmt.Fprintf(p.out, ": %s", o.Detail)
		}
		fmt.Fprintln(p.out)
	}
	for {
		answer := strings.ToLower(p.ask(fmt.Sprintf("Choose 1-%d", len(options)), strconv.Itoa(fallback+1)))
		if n, err := strconv.Atoi(answer); err == nil && n >= 1 && n <= len(options) {
			return n - 1, nil
		}
		for i, o := range options {
			if answer == strings.ToLower(o.Key) || answer == strings.ToLower(o.Label) {
				return i, nil
			}
		}
		fmt.Fprintf(p.out, "%q is not one of them.\n", answer)
	}
}

// menu draws options under title and moves the selection with the arrow keys
// (or j and k, or a number) until Enter. The terminal is in raw mode, so lines
// end in \r\n and Ctrl-C arrives as a byte rather than a signal.
func (p *prompter) menu(title string, options []option, selected int) (int, error) {
	width := 80
	if w, _, err := term.GetSize(p.fd); err == nil && w > 0 {
		width = w
	}
	fmt.Fprint(p.out, "\x1b[?25l") // hide the cursor
	defer fmt.Fprint(p.out, "\x1b[?25h")
	fmt.Fprintf(p.out, "%s \x1b[2m(↑/↓, Enter)\x1b[0m\r\n", fit(title, width-14))
	draw := func() {
		for i, o := range options {
			line := fit("  "+o.Label, width-1)
			detail := ""
			if o.Detail != "" {
				if room := width - 1 - utf8.RuneCountInString(line) - 3; room > 8 {
					detail = "\x1b[2m  " + fit(o.Detail, room) + "\x1b[0m"
				}
			}
			if i == selected {
				line = "\x1b[1;36m❯" + strings.TrimPrefix(line, " ") + "\x1b[0m"
			}
			fmt.Fprintf(p.out, "\r\x1b[2K%s%s\r\n", line, detail)
		}
	}
	redraw := func() {
		fmt.Fprintf(p.out, "\x1b[%dA", len(options))
		draw()
	}
	// done replaces the menu with one line: the title and the answer.
	done := func(answer string) {
		fmt.Fprintf(p.out, "\x1b[%dA\r\x1b[J%s %s\r\n", len(options)+1, title, answer)
	}
	draw()
	for {
		b, err := p.in.ReadByte()
		if err != nil {
			done("(no answer)")
			return -1, err
		}
		switch {
		case b == '\r' || b == '\n':
			done("\x1b[36m" + options[selected].Label + "\x1b[0m")
			return selected, nil
		case b == 3 || b == 'q' || (b == 0x1b && p.in.Buffered() == 0):
			done("(stopped)")
			return -1, errStopped
		case b == 0x1b:
			// An arrow key: ESC [ A (up) or ESC [ B (down), or ESC O A/B.
			if next, _ := p.in.ReadByte(); next == '[' || next == 'O' {
				switch key, _ := p.in.ReadByte(); key {
				case 'A':
					selected = (selected + len(options) - 1) % len(options)
				case 'B':
					selected = (selected + 1) % len(options)
				}
			}
		case b == 'k':
			selected = (selected + len(options) - 1) % len(options)
		case b == 'j' || b == '\t':
			selected = (selected + 1) % len(options)
		case b >= '1' && b <= '9' && int(b-'1') < len(options):
			selected = int(b - '1')
		default:
			continue
		}
		redraw()
	}
}

// fit cuts text to at most width characters, ending it with … when cut.
func fit(text string, width int) string {
	if width < 1 || utf8.RuneCountInString(text) <= width {
		return text
	}
	runes := []rune(text)
	return string(runes[:width-1]) + "…"
}
