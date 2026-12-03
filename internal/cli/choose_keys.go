package cli

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"golang.org/x/term"
)

// chooseKeys lets the user pick an option with the arrow keys (or j/k) and
// Enter; typing a number moves to that option. It is used only when both
// stdin and the output are terminals that can be put into raw mode and the
// list fits on the screen. ok is false when it was not used, and the caller
// falls back to typed numbers.
func (p *prompter) chooseKeys(options []string, def int) (idx int, ok bool, err error) {
	in, isIn := p.in.(*os.File)
	out, isOut := p.w.(*os.File)
	if !isIn || !isOut || !term.IsTerminal(int(in.Fd())) || !term.IsTerminal(int(out.Fd())) || !enableVT(out) {
		return 0, false, nil
	}
	width, height, serr := term.GetSize(int(out.Fd()))
	if serr != nil || width <= 0 || height < 6 || !fitsWindow(options, width, height-3) {
		return 0, false, nil
	}
	fd := int(in.Fd())
	st, rerr := term.MakeRaw(fd)
	if rerr != nil {
		return 0, false, nil
	}
	// Record the state so that an interrupt (Ctrl-C, SIGTERM) restores the
	// terminal and shows the cursor that the menu hides.
	p.mu.Lock()
	p.hidden, p.hiddenFd, p.cursorHidden = st, fd, true
	p.mu.Unlock()
	restore := func() {
		p.mu.Lock()
		if p.hidden != nil {
			_ = term.Restore(fd, p.hidden)
			p.hidden = nil
		}
		p.cursorHidden = false // selectOption shows it again when it returns
		p.mu.Unlock()
	}
	defer restore()

	hint := !p.hinted
	p.hinted = true
	// Leave room for the label, the hint and the line being typed after.
	idx, err = selectOption(p.r, p.w, options, def, width, height-3, hint, func() {
		// Raw mode delivers Ctrl-C as a key instead of a signal.
		p.interrupted()
	})
	return idx, true, err
}

const (
	keyCtrlC = 3
	keyCtrlD = 4
	keyEsc   = 27
)

// selectOption runs the arrow-key menu on a terminal in raw mode: r yields
// key presses, w is the terminal. It returns the chosen index.
// The key hint is shown when hint is set (the first menu of a command). A
// list taller than maxRows scrolls (maxRows <= 0: no limit).
func selectOption(r *bufio.Reader, w io.Writer, options []string, def, width, maxRows int, hint bool, interrupt func()) (int, error) {
	cur, digits := def, ""
	color := os.Getenv("NO_COLOR") == ""
	if hint {
		fmt.Fprint(w, dim(w, "  (↑/↓ to move, Enter to select, or type a number)")+"\r\n")
	}
	drawn, top := 0, 0
	draw := func() {
		if drawn > 0 {
			fmt.Fprintf(w, "\x1b[%dA\r\x1b[J", drawn)
		}
		var from, to int
		from, to, top = window(options, cur, top, width, maxRows)
		var b strings.Builder
		if from > 0 {
			b.WriteString(dim(w, fmt.Sprintf("    ↑ %d more", from)) + "\r\n")
		}
		b.WriteString(renderOptions(options, from, to, cur, color))
		if to < len(options) {
			b.WriteString(dim(w, fmt.Sprintf("    ↓ %d more", len(options)-to)) + "\r\n")
		}
		fmt.Fprint(w, b.String())
		drawn = strings.Count(b.String(), "\n") + extraRows(options, from, to, cur, width)
	}
	fmt.Fprint(w, "\x1b[?25l") // hide the cursor while the menu is shown
	defer fmt.Fprint(w, "\x1b[?25h")
	draw()
	// Escape sequences are parsed one byte at a time, so a sequence split
	// across reads (a slow or remote terminal) is still recognized. A lone
	// Escape is ignored: the key after it is handled as usual.
	const (
		escNone  = iota
		escStart // ESC read
		escSeq   // ESC [ or ESC O read, waiting for the final byte
	)
	esc := escNone
	for {
		b, err := r.ReadByte()
		if err != nil {
			fmt.Fprint(w, "\r\n")
			return 0, errInputEnded
		}
		switch esc {
		case escStart:
			esc = escNone
			if b == '[' || b == 'O' {
				esc = escSeq
				continue
			}
		case escSeq:
			if b >= 0x20 && b <= 0x3f {
				continue // parameter or intermediate byte, e.g. ESC [ 1 ; 5 A
			}
			esc = escNone
			if b < 0x40 || b > 0x7e {
				break // not a valid sequence: handle the byte as a key
			}
			switch b {
			case 'A':
				cur = (cur - 1 + len(options)) % len(options)
			case 'B':
				cur = (cur + 1) % len(options)
			case 'H':
				cur = 0
			case 'F':
				cur = len(options) - 1
			default:
				continue
			}
			digits = ""
			draw()
			continue
		}
		switch {
		case b == '\r' || b == '\n':
			return cur, nil
		case b == keyCtrlC:
			interrupt()             // shows the cursor again before exiting
			return 0, errInputEnded // only reached if interrupt returns (tests)
		case b == keyCtrlD:
			fmt.Fprint(w, "\r\n")
			return 0, errInputEnded
		case b == keyEsc:
			esc = escStart
			continue
		case b == 'k':
			cur, digits = (cur-1+len(options))%len(options), ""
		case b == 'j':
			cur, digits = (cur+1)%len(options), ""
		case b >= '0' && b <= '9':
			// One or more digits move to that option; a digit that would
			// make an invalid number starts a new one.
			n := atoiSmall(digits + string(b))
			if n < 1 || n > len(options) {
				digits, n = string(b), atoiSmall(string(b))
			} else {
				digits += string(b)
			}
			if n < 1 || n > len(options) {
				digits = ""
				continue
			}
			cur = n - 1
		default:
			continue
		}
		draw()
	}
}

func atoiSmall(s string) int {
	n := 0
	for _, c := range s {
		n = n*10 + int(c-'0')
		if n > 1_000_000 {
			return -1
		}
	}
	return n
}

// optionLine is the text of one menu line, without color.
func optionLine(options []string, i, cur int) string {
	mark := " "
	if i == cur {
		mark = "❯"
	}
	return fmt.Sprintf("  %s %d) %s", mark, i+1, options[i])
}

// fitsWindow reports whether every option fits in the rows a scrolling
// window leaves for options (maxRows minus the two "more" lines), or the whole
// list fits without scrolling. A longer option could not be shown in full,
// and the menu could not redraw in place, so typed numbers are used instead.
func fitsWindow(options []string, width, maxRows int) bool {
	if listRows(options, 0, width) <= maxRows {
		return true
	}
	for i := range options {
		if lineRows(optionLine(options, i, i), width) > maxRows-2 {
			return false
		}
	}
	return true
}

// window returns the options [from, to) to show so that cur is visible and
// the list fits in maxRows rows, keeping the previous top when possible.
func window(options []string, cur, top, width, maxRows int) (from, to, newTop int) {
	if maxRows <= 0 || listRows(options, cur, width) <= maxRows {
		return 0, len(options), 0
	}
	budget := maxRows - 2 // the "more" lines
	rows := func(i int) int { return lineRows(optionLine(options, i, cur), width) }
	if cur < top {
		top = cur
	}
	for {
		used := 0
		for i := top; i <= cur; i++ {
			used += rows(i)
		}
		if used <= budget || top == cur {
			break
		}
		top++
	}
	used, to := 0, top
	for to < len(options) && used+rows(to) <= budget {
		used += rows(to)
		to++
	}
	if to <= cur {
		to = cur + 1
	}
	return top, to, top
}

// extraRows counts the additional rows taken by wrapped option lines.
func extraRows(options []string, from, to, cur, width int) int {
	n := 0
	for i := from; i < to; i++ {
		n += lineRows(optionLine(options, i, cur), width) - 1
	}
	return n
}

func lineRows(s string, width int) int {
	return max(1, (utf8.RuneCountInString(s)+width-1)/width)
}

// renderOptions draws options [from, to) for raw mode (lines end in \r\n).
func renderOptions(options []string, from, to, cur int, color bool) string {
	var b strings.Builder
	for i := from; i < to; i++ {
		line := optionLine(options, i, cur)
		if i == cur && color {
			line = "\x1b[1;36m" + line + "\x1b[0m"
		}
		b.WriteString(line + "\r\n")
	}
	return b.String()
}

// listRows is the number of terminal rows the menu takes, counting wrapped lines.
func listRows(options []string, cur, width int) int {
	rows := 0
	for i := range options {
		rows += lineRows(optionLine(options, i, cur), width)
	}
	return rows
}

// dim renders s in a lighter color when w is a terminal (unless NO_COLOR is set).
func dim(w io.Writer, s string) string {
	f, ok := w.(*os.File)
	if !ok || !term.IsTerminal(int(f.Fd())) || os.Getenv("NO_COLOR") != "" || !enableVT(f) {
		return s
	}
	return "\x1b[2m" + s + "\x1b[0m"
}
