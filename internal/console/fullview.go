package console

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mattn/go-runewidth"

	"github.com/andr2116d/doggie-assistant/internal/sound"
)

// ScreenTexts are the words the full screen shows, in the user's language.
type ScreenTexts struct {
	Online, Offline string // the connection, on the top bar
	Channel         string // the conversation's channel, on the top bar
	// Hints go below the input box, on the left and on the right.
	Hints, HintsRight string
	Tasks, Notices    string // the panel's two cards
	NoTasks           string // in the tasks card while there are none
	TooSmall          string // alone on a screen too small for the chat
	// Newer tells how many messages came while scrolled up.
	Newer func(n int) string
	// Copied tells, for a moment, that what was marked was copied.
	Copied string
	// Clock tells the time on the top bar; nil shows none.
	Clock func(time.Time) string
}

// ScreenOptions configures a Screen.
type ScreenOptions struct {
	Name string // the assistant's, on the edge of its replies
	// MaxRunes bounds what is typed; zero means no bound.
	MaxRunes int
	// Forget reports the submitted lines not to keep for Up and Down.
	Forget func(line string) bool
	// Commands show in a menu above the box as one is typed, and complete
	// it.
	Commands []Command
	Texts    ScreenTexts
	// Colors is how much color to use. OpenScreen sets it from the
	// environment.
	Colors Profile
	// Bell plays a bell on this machine's speakers, returning once it is
	// heard; Ring falls back to the terminal's bell if it is nil or fails.
	// OpenScreen sets it unless the user is on another machine.
	Bell func(context.Context) error
}

// NoticeKind is what a notice tells: it picks its mark and color.
type NoticeKind = noteKind

// Kinds of notices.
const (
	NoticeInfo = noteInfo
	NoticeGood = noteGood
	NoticeWait = noteWait
	NoticeBad  = noteBad
)

// Screen is a chat that fills the terminal: the conversation in bubbles, a
// panel of tasks, and a box to type in. Its methods may be called from any
// goroutine; what they show is drawn in the next frame.
type Screen struct {
	ops   chan func(*view)
	lines chan string
	hides chan hiddenAsk
	stop  chan struct{}
	done  chan struct{}
	once  sync.Once
	// playBell is ScreenOptions.Bell; ringing is set while it plays.
	playBell func(context.Context) error
	ringing  atomic.Bool
}

// OpenScreen starts a Screen on in and out, which must be terminals; it
// keeps them in raw mode until Close.
func OpenScreen(in, out *os.File, opts ScreenOptions) (*Screen, error) {
	t, err := openTerminal(in, out)
	if err != nil {
		return nil, err
	}
	opts.Colors = DetectProfile(os.Getenv)
	dir, err := sound.Dir()
	if err == nil && os.Getenv("SSH_CONNECTION") == "" { // else the speakers here aren't the user's
		sounds := sound.NewLibrary(nil, dir)
		opts.Bell = func(ctx context.Context) error { return sounds.Play(ctx, "bell") }
	}
	return NewScreen(t, opts), nil
}

// NewScreen starts a Screen on t.
func NewScreen(t Terminal, opts ScreenOptions) *Screen {
	s := &Screen{
		ops:      make(chan func(*view), 64),
		lines:    make(chan string),
		hides:    make(chan hiddenAsk),
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
		playBell: opts.Bell,
	}
	go s.run(t, opts)
	return s
}

// Lines delivers each line the user submits. It is closed when the user
// quits (Ctrl+C or Ctrl+D on an empty line), at the end of the input, or on
// Close.
func (s *Screen) Lines() <-chan string { return s.lines }

// IsInteractive reports true: a Screen always edits lines on a terminal.
func (s *Screen) IsInteractive() bool { return true }

// do runs f on the view in its goroutine, unless the screen is closed.
func (s *Screen) do(f func(*view)) {
	select {
	case s.ops <- f:
	case <-s.done:
	}
}

// Write shows each line of p as a note of the chat. Control characters are
// dropped, so the text may come from anyone.
func (s *Screen) Write(p []byte) (int, error) {
	text := strings.TrimRight(string(p), "\n")
	select {
	case <-s.done:
		return 0, ErrClosed
	default:
	}
	s.do(func(v *view) {
		for line := range strings.SplitSeq(text, "\n") {
			v.convo.say(fromChat, "", strings.TrimPrefix(line, "· "), noteInfo)
		}
	})
	return len(p), nil
}

// Said shows text the user said before, e.g. on opening the conversation.
func (s *Screen) Said(text string) {
	s.do(func(v *view) { v.convo.say(fromUser, "", text, noteInfo) })
}

// SaidElsewhere shows text said in the conversation on another channel,
// under label, e.g. "voice:kitchen".
func (s *Screen) SaidElsewhere(label, text string) {
	s.do(func(v *view) { v.convo.say(fromElsewhere, label, text, noteInfo) })
}

// Stream adds text to the assistant's reply id, starting it if new. The
// text flows in at a steady pace.
func (s *Screen) Stream(id, text string) {
	s.do(func(v *view) { v.convo.stream(id, text); v.pacing = true })
}

// Reply ends the reply id with its whole text, which corrects what came
// in pieces; a reply never streamed shows at once.
func (s *Screen) Reply(id, text string) {
	s.do(func(v *view) { v.convo.finish(id, text); v.pacing = true })
}

// Notice shows text under the message id, or on its own if there is none.
func (s *Screen) Notice(id string, kind NoticeKind, text string) {
	s.do(func(v *view) {
		n := notice{kind, strings.TrimSpace(OneLine(text))}
		// One under its reply is already told there.
		if !v.convo.noteOn(id, notice{kind, text}) {
			v.remember(n)
		}
	})
}

// bell is the control character that sounds a terminal's bell.
const bell = "\a"

// maxRing bounds how long the bell may take to play.
const maxRing = 10 * time.Second

// Ring calls the user to what was just shown. It plays the bell on this
// machine's speakers or, where it can't, sounds the terminal's bell, which
// many terminals keep silent or show only as a flash or a mark on their
// tab. While the bell plays, another ring adds nothing.
func (s *Screen) Ring() {
	if s.playBell == nil {
		s.ringTerminal()
		return
	}
	if !s.ringing.CompareAndSwap(false, true) {
		return
	}
	// Ends when the bell does, at most after maxRing.
	go func() {
		defer s.ringing.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), maxRing)
		defer cancel()
		if s.playBell(ctx) != nil {
			s.ringTerminal()
		}
	}()
}

func (s *Screen) ringTerminal() {
	s.do(func(v *view) { v.fs.t.Write([]byte(bell)) })
}

// SetConnection shows whether the chat is connected, and how, on the top
// bar.
func (s *Screen) SetConnection(online bool, status string) {
	s.do(func(v *view) { v.online, v.status = online, status })
}

// SetActivity shows the assistant at work below the newest message, with
// text telling what it does and, once it goes long, for how long; empty
// text removes it.
func (s *Screen) SetActivity(text string) {
	s.do(func(v *view) {
		text = strings.TrimSpace(OneLine(text))
		if text != "" && v.activity == "" {
			v.activitySince = time.Now()
		}
		v.activity = text
	})
}

// SetStatus shows text, e.g. the tasks running, below the input box in
// place of the hints; empty text brings the hints back.
func (s *Screen) SetStatus(text string) {
	s.do(func(v *view) { v.taskStatus = strings.TrimSpace(OneLine(text)) })
}

// AskHidden has the user type the next line unseen, after prompt, as a
// password, and delivers it on the returned channel, never on Lines. What
// was being typed waits meanwhile. Ctrl+C, or Ctrl+D on an empty line,
// cancel it, which delivers an empty line, as does a newer AskHidden. The
// channel is closed if the screen closes first.
func (s *Screen) AskHidden(prompt string) <-chan string {
	answer := make(chan string, 1)
	select {
	case s.hides <- hiddenAsk{prompt, answer}:
	case <-s.done:
		close(answer)
	}
	return answer
}

// Close ends the screen and puts the terminal back as it was.
func (s *Screen) Close() error {
	s.once.Do(func() { close(s.stop) })
	<-s.done
	return nil
}

// view is the state of a Screen, owned by its goroutine.
type view struct {
	opts      ScreenOptions
	fs        *fullScreen
	lk        looks
	convo     *conversation
	ed        *editor
	online    bool
	status    string
	panelMode panelMode
	// narrow is set on a screen with no room for the panel beside the
	// conversation; there overPanel shows it in the conversation's place.
	narrow    bool
	overPanel bool
	tasks     []TaskView
	moreTasks string
	notices   []notice // the last ones that weren't only information
	pacing    bool     // a reply may have text to pace in
	// activity is what the assistant does, since activitySince; taskStatus
	// replaces the hints while set.
	activity      string
	activitySince time.Time
	taskStatus    string
	// unfocused is set while the window is in the background, where
	// nothing needs to move.
	unfocused bool
	// sel is the text marked with the mouse; copiedAt when it was last
	// copied, which the hints tell for a while.
	sel      selection
	copiedAt time.Time
	// menuSel is the command chosen in the menu, for what was typed when
	// it was chosen, menuLine.
	menuSel  int
	menuLine string
	// paints counts the frames made, drawn or not; quiet is set by an op
	// that changes nothing on screen, so it asks for none.
	paints int
	quiet  bool
	// inputScroll is the first row of what is typed shown in the box.
	inputScroll int
	body        rect // where the conversation was last drawn
}

func (s *Screen) run(t Terminal, opts ScreenOptions) {
	defer close(s.done)
	fs := newFullScreen(t, opts.Colors)
	v := &view{
		opts: opts, fs: fs, lk: newLooks(fs.styles, violetMint),
		convo: newConversation(opts.Name), ed: newEditor(opts.MaxRunes, opts.Forget),
	}
	fs.guard(func() { s.loop(t, v) })
}

func (s *Screen) loop(t Terminal, v *view) {
	q := lineQueue{lines: s.lines}
	fs := v.fs
	if err := fs.enter(); err != nil {
		q.close()
		t.Restore()
		return
	}
	input := reader(t, s.done)
	var dec decoder
	pace, anim := newClock(), newClock()
	defer pace.stop()
	defer anim.stop()
	defer fs.gate.stop()
	minute := time.NewTimer(untilNextMinute(time.Now()))
	defer minute.Stop()
	// count is set while a task counts down, for when it says another
	// second.
	var count <-chan time.Time
	// A terminal that doesn't tell when it changes size, as on Windows, is
	// asked now and then.
	var poll <-chan time.Time
	if t.Resized() == nil {
		ticker := time.NewTicker(sizePoll)
		defer ticker.Stop()
		poll = ticker.C
	}
	want := func() { fs.gate.want(time.Now()) }
	draw := func() {
		fs.fit()
		fs.draw(v.paint)
		fs.gate.drawn(time.Now())
	}
	draw()
	for {
		q.closeIfDone()
		if v.pacing {
			pace.start(frameEvery)
			v.pacing = false
		}
		// The dots move only where they can be seen: in front, at the bottom.
		if v.activity != "" && !v.unfocused && v.convo.scroll == 0 {
			anim.start(activityEvery)
		} else {
			anim.stop()
		}
		count = nil
		if d, ok := nextCount(v.tasks, time.Now()); ok {
			count = time.After(d)
		}
		select {
		case <-count:
			want()
		case p, ok := <-input:
			if !ok {
				input = nil
				q.ending = true
				continue
			}
			for _, k := range dec.feed(p) {
				if k.kind == keyMouse {
					v.mouse(k.mouse, t, s)
					continue
				}
				v.sel = selection{} // a key ends what was marked
				v.key(k, &q)
			}
			want()
		case op := <-s.ops:
			op(v)
			if !v.quiet {
				want()
			}
			v.quiet = false
		case ask := <-s.hides:
			if q.hidden != nil {
				q.hidden <- "" // replaced
			}
			q.hidden = ask.answer
			v.ed.hide(ask.prompt)
			want()
		case <-anim.c:
			v.convo.phase++
			want()
		case <-pace.c:
			if !v.convo.pace() {
				pace.stop()
			}
			want()
		case <-fs.gate.c:
			draw()
		case <-t.Resized():
			want()
		case <-poll:
			if fs.fit() {
				want()
			}
		case <-minute.C:
			minute.Reset(untilNextMinute(time.Now()))
			want()
		case q.send() <- q.next():
			q.sent()
		case <-s.stop:
			fs.leave()
			t.Restore()
			q.close()
			if q.hidden != nil {
				close(q.hidden)
			}
			return
		}
	}
}

func untilNextMinute(now time.Time) time.Duration {
	return now.Truncate(time.Minute).Add(time.Minute).Sub(now)
}

// key applies a key: to the conversation's view, or to what is typed.
func (v *view) key(k key, q *lineQueue) {
	if q.ending {
		return
	}
	page := max(v.body.h-2, 1)
	switch k.kind {
	case keyPageUp:
		v.convo.scrollBy(page)
		return
	case keyPageDown:
		v.convo.scrollBy(-page)
		return
	case keyScrollUp:
		v.convo.scrollBy(1)
		return
	case keyScrollDown:
		v.convo.scrollBy(-1)
		return
	case keyTop:
		v.convo.scrollBy(1 << 30)
		return
	case keyBottom:
		v.convo.scrollBy(-(1 << 30))
		return
	case keyTab:
		switch c, ok := v.chosen(); {
		case ok:
			v.complete(c, true)
		case v.narrow:
			v.overPanel = !v.overPanel
		case v.showsPanel():
			v.panelMode = panelOff
		default:
			v.panelMode = panelOn
		}
		return
	case keyRight:
		if c, ok := v.chosen(); ok {
			v.complete(c, false)
			return
		}
	case keyUp, keyDown:
		if items := v.menu(); len(items) > 0 {
			step := 1
			if k.kind == keyUp {
				step = len(items) - 1
			}
			v.menuSel = (v.menuSel + step) % len(items)
			return
		}
	case keyEnter:
		// Enter takes the command chosen; one that needs more waits for it.
		if c, ok := v.chosen(); ok && string(v.ed.line) != c.Name {
			v.complete(c, true)
			if c.Args {
				return
			}
		}
	case keyFocusIn, keyFocusOut:
		v.unfocused = k.kind == keyFocusOut
		return
	case keyRedraw:
		v.fs.painter.invalidate()
		return
	}
	hidden := v.ed.hidden
	act, line := v.ed.apply(k)
	switch act {
	case actSubmit:
		if hidden {
			q.hidden <- line
			q.hidden = nil
			return
		}
		q.pending = append(q.pending, line)
		v.overPanel = false // back to the conversation, where the reply comes
		if !isBlank(line) {
			v.convo.say(fromUser, "", line, noteInfo)
			v.convo.scrollBy(-(1 << 30))
		}
	case actQuit:
		q.ending = true
	}
}

// Command is a command the user may type, as the menu shows it.
type Command struct {
	Name string // e.g. "/tasks"
	Hint string // what it does, in a few words
	// Args is set when it takes more after its name, e.g. a task's id.
	Args bool
	// Tasks, if set, is which tasks it is about: once the command is
	// typed, the menu offers those tasks to choose from.
	Tasks TaskChoice
	// Text is set when it takes text after the task, e.g. an answer.
	Text bool
}

// TaskChoice is which of the tasks shown a command may be about.
type TaskChoice uint8

// The tasks a command may be about.
const (
	NoTasks      TaskChoice = iota // it isn't about a task
	AnyTask                        // any task shown
	WaitingTasks                   // the ones waiting for an answer
)

// maxMenuRows bounds the commands the menu shows at once.
const maxMenuRows = 6

// menu is the commands starting with what is typed, while a command is
// being typed at the end of one line: none once it is typed whole.
func (v *view) menu() []Command {
	line := string(v.ed.line)
	if v.ed.hidden || !strings.HasPrefix(line, "/") || strings.ContainsRune(line, '\n') || v.ed.pos != len(v.ed.line) {
		return nil
	}
	items := v.taskChoices(line)
	for _, c := range v.opts.Commands {
		if strings.HasPrefix(c.Name, line) {
			items = append(items, c)
		}
	}
	if len(items) == 1 && items[0].Name == line {
		return nil
	}
	if line != v.menuLine { // what is typed changed: back to the first
		v.menuLine, v.menuSel = line, 0
	}
	v.menuSel = min(v.menuSel, max(len(items)-1, 0))
	return items
}

// taskChoices are the tasks to choose from once a command about a task is
// typed, each as that command on that task: the ones whose id starts with
// what is typed after it.
func (v *view) taskChoices(line string) []Command {
	var items []Command
	for _, c := range v.opts.Commands {
		id, ok := strings.CutPrefix(line, c.Name+" ")
		if !ok || c.Tasks == NoTasks || strings.ContainsRune(id, ' ') {
			continue
		}
		for _, t := range v.tasks {
			if strings.HasPrefix(t.ID, id) && (t.Waiting || c.Tasks == AnyTask) {
				items = append(items, Command{Name: c.Name + " " + t.ID, Hint: t.Title, Args: c.Text})
			}
		}
	}
	return items
}

// chosen is the command chosen in the menu, if it shows.
func (v *view) chosen() (Command, bool) {
	items := v.menu()
	if len(items) == 0 {
		return Command{}, false
	}
	return items[v.menuSel], true
}

// complete types command c whole, and a space after it if it takes more
// and spaced is set.
func (v *view) complete(c Command, spaced bool) {
	line := c.Name
	if c.Args && spaced {
		line += " "
	}
	v.ed.set([]rune(line))
}

// ghost is the rest of the command chosen in the menu, shown after what
// is typed.
func (v *view) ghost() string {
	c, ok := v.chosen()
	if !ok {
		return ""
	}
	return strings.TrimPrefix(c.Name, string(v.ed.line))
}

// drawMenu draws the commands being typed in a card above the input box,
// the one chosen marked.
func (v *view) drawMenu(g *grid, r regions, items []Command) {
	lk := v.lk
	nameW, hintW := 0, 0
	for _, c := range items {
		nameW, hintW = max(nameW, textWidth(c.Name)), max(hintW, textWidth(c.Hint))
	}
	rows := min(len(items), maxMenuRows, r.input.y-r.body.y-2)
	if rows < 1 {
		return
	}
	w := min(nameW+hintW+7, r.input.w-4)
	box := rect{r.input.x + 2, r.input.y - rows - 2, w, rows + 2}
	g.fill(box.x, box.y, box.w, box.h, lk.base)
	border(g, box, lk.box)
	first := min(max(v.menuSel-rows+1, 0), len(items)-rows) // keep the chosen one in sight
	for i := range rows {
		c := items[first+i]
		y := box.y + 1 + i
		name, hint := lk.prompt, lk.muted
		if first+i == v.menuSel {
			g.fill(box.x+1, y, box.w-2, 1, lk.you)
			name, hint = lk.menuName, lk.menuHint
		}
		x := g.text(box.x+2, y, box.x+box.w-2, c.Name, name)
		textIn(g, max(x+2, box.x+2+nameW+3), y, box.x+box.w-2, c.Hint, hint)
	}
}

// paint draws the whole screen, and returns where the cursor goes.
func (v *view) paint(g *grid) (int, int, bool) {
	v.paints++
	t := v.opts.Texts
	width := g.W - 8 // the box's frame, margins, prompt and padding
	rows, _, _ := inputRows(v.ed.line, v.ed.pos, max(width, 1))
	r := layout(g.W, g.H, v.showsPanel(), len(rows))
	c := chrome{
		name: v.opts.Name, online: v.online, status: v.status, channel: t.Channel,
		hints: t.Hints, hintsRight: t.HintsRight, tooSmall: t.TooSmall,
	}
	if c.status == "" {
		c.status = t.Offline
		if v.online {
			c.status = t.Online
		}
	}
	if t.Clock != nil {
		c.clock = t.Clock(time.Now())
	}
	if v.taskStatus != "" && r.panel.empty() {
		c.hints = v.taskStatus // where the panel doesn't show the tasks
	}
	if time.Since(v.copiedAt) < copiedFor && t.Copied != "" {
		c.hints = t.Copied
	}
	v.convo.activity = ""
	if d := time.Since(v.activitySince); v.activity != "" && d >= activityDelay {
		v.convo.activity = v.activity
		if d >= shownAfter {
			v.convo.activity += " · " + since(d)
		}
	}
	drawChrome(g, r, v.lk, c)
	if r.tooSmall {
		return 0, 0, false
	}
	v.body = r.body
	v.narrow = panelWidth(g.W) == 0
	v.overPanel = v.overPanel && v.narrow
	switch {
	case v.overPanel:
		w := min(r.body.w, overPanelCols)
		v.drawPanel(g, rect{centered(r.body, w), r.body.y, w, r.body.h})
	default:
		v.convo.draw(g, r.body, v.lk, t.Newer)
	}
	if !r.panel.empty() {
		v.drawPanel(g, r.panel)
	}
	if items := v.menu(); len(items) > 0 {
		v.drawMenu(g, r, items)
	}
	if v.sel.on {
		v.highlight(g)
	}
	x, y := v.drawInput(g, r.input)
	return x, y, true
}

// drawInput draws what is typed in the box, and returns where the cursor
// goes.
func (v *view) drawInput(g *grid, box rect) (int, int) {
	left, right := box.x+5, box.x+box.w-3
	if v.ed.hidden {
		x := textIn(g, left, box.y+1, right, string(v.ed.hiddenPrompt), v.lk.hint)
		return min(x, right-1), box.y + 1
	}
	rows, crow, ccol := inputRows(v.ed.line, v.ed.pos, right-left)
	shown := box.h - 2
	v.inputScroll = min(max(v.inputScroll, crow-shown+1), crow)
	for i := range shown {
		if v.inputScroll+i < len(rows) {
			g.text(left, box.y+1+i, right, string(rows[v.inputScroll+i]), v.lk.input)
		}
	}
	cx, cy := left+ccol, box.y+1+crow-v.inputScroll
	if gh := v.ghost(); gh != "" {
		textIn(g, cx, cy, right, gh, v.lk.hint)
	}
	return cx, cy
}

// inputRows breaks what is typed into rows width columns wide, at its
// newlines and where a row is full, and tells the row and column of the
// cursor at rune pos.
func inputRows(line []rune, pos, width int) (rows [][]rune, crow, ccol int) {
	rows = [][]rune{nil}
	col := 0
	for i := 0; i <= len(line); i++ {
		if i == pos {
			if col >= width { // at the end of a full row: on the next
				rows = append(rows, nil)
				col = 0
			}
			crow, ccol = len(rows)-1, col
		}
		if i == len(line) {
			break
		}
		r := line[i]
		if r == '\n' {
			rows = append(rows, nil)
			col = 0
			continue
		}
		w := runewidth.RuneWidth(r)
		if col+w > width {
			rows = append(rows, nil)
			col = 0
		}
		rows[len(rows)-1] = append(rows[len(rows)-1], r)
		col += w
	}
	return rows, crow, ccol
}

// activityEvery is how often the light moves over the dots of the
// assistant at work: a few times a second is enough to look alive.
// activityDelay is how long an activity waits to show, so one set and
// cleared at once, as between two blocks of a reply, never does. Variables
// so tests can change them.
var (
	activityEvery = 150 * time.Millisecond
	activityDelay = 300 * time.Millisecond
)

// TaskView is a task as the panel shows it.
type TaskView struct {
	ID, Title string
	// Detail tells how it goes, e.g. "5/10 s", or what it waits for.
	Detail string
	// Percent is how far it is, 1-100, or 0 to show no bar.
	Percent int
	// Waiting is set while it waits for an answer.
	Waiting bool
	// EndsAt is when it expects to end, if it told: the panel counts down
	// to it, with a bar that fills from Since, when it started counting.
	EndsAt, Since time.Time
	// Paused is how long it has left while it is paused, or 0: the panel
	// shows that time standing still.
	Paused time.Duration
}

// SetTasks shows tasks in the panel, with more below them, e.g. how many
// run in other conversations. The panel opens by itself when there are
// some, unless the user closed it.
func (s *Screen) SetTasks(tasks []TaskView, more string) {
	tasks = slices.Clone(tasks)
	s.do(func(v *view) { v.tasks, v.moreTasks = tasks, strings.TrimSpace(OneLine(more)) })
}

// panelMode is what the user asked of the panel.
type panelMode uint8

const (
	panelOn panelMode = iota // the default: open
	panelOff
)

// maxPanelNotices bounds the notices the panel keeps.
const maxPanelNotices = 8

// overPanelCols is how wide the panel is at the most when it shows in the
// conversation's place.
const overPanelCols = 64

// showsPanel reports whether the panel is wanted now.
func (v *view) showsPanel() bool { return v.panelMode == panelOn }

// remember keeps a notice for the panel, unless it is only information.
// The panel keeps the ones that belong to no reply.
func (v *view) remember(n notice) {
	if n.kind == noteInfo {
		return
	}
	v.notices = append(v.notices, n)
	if len(v.notices) > maxPanelNotices {
		v.notices = slices.Delete(v.notices, 0, 1)
	}
}

// drawPanel draws the panel's cards: the tasks, and below them the last
// notices when there is room.
func (v *view) drawPanel(g *grid, r rect) {
	lk, t := v.lk, v.opts.Texts
	inner := rect{r.x + 1, r.y, r.w - 2, r.h}
	rows := v.taskRows(inner.w - 4)
	tasksH := min(len(rows)+2, inner.h)
	v.card(g, rect{inner.x, inner.y, inner.w, tasksH}, t.Tasks, rows)
	noticesY := inner.y + tasksH + 1
	if len(v.notices) == 0 || inner.y+inner.h-noticesY < 3 {
		return
	}
	var notes []cardRow
	for i := len(v.notices) - 1; i >= 0; i-- {
		n := v.notices[i]
		mark, st := "✓", lk.good
		switch n.kind {
		case noteWait:
			mark, st = "?", lk.wait
		case noteBad:
			mark, st = "✗", lk.bad
		}
		lines := wrapLines(n.text, inner.w-6)
		notes = append(notes, cardRow{mark: mark, markStyle: st, left: lines[0], leftStyle: lk.text})
		if len(lines) > 1 {
			notes = append(notes, cardRow{left: "  " + lines[1], leftStyle: lk.text})
		}
	}
	h := min(len(notes)+2, inner.y+inner.h-noticesY)
	v.card(g, rect{inner.x, noticesY, inner.w, h}, t.Notices, notes)
}

// cardRow is one row inside a card: a mark, text on the left, text on the
// right, or a bar.
type cardRow struct {
	mark      string
	markStyle styleID
	left      string
	leftStyle styleID
	right     string
	// isBar draws a bar instead, bar of the way done (0 to 1).
	isBar bool
	bar   float64
}

// taskRows are the rows the tasks take in a card w columns wide inside.
func (v *view) taskRows(w int) []cardRow {
	lk := v.lk
	if len(v.tasks) == 0 && v.moreTasks == "" {
		return []cardRow{{left: v.opts.Texts.NoTasks, leftStyle: lk.muted}}
	}
	var rows []cardRow
	for i, t := range v.tasks {
		if i > 0 {
			rows = append(rows, cardRow{})
		}
		mark, st := "●", lk.name
		if t.Waiting {
			mark, st = "?", lk.wait
		}
		right, bar := "", -1.0
		switch {
		case t.Paused > 0 && !t.Waiting:
			mark, st, right = "‖", lk.muted, countdown(t.Paused)
		case t.counting():
			right, bar = t.left(time.Now())
		case t.Percent > 0:
			right, bar = fmt.Sprintf("%d%%", min(t.Percent, 100)), float64(min(t.Percent, 100))/100
		}
		// The title takes up to two rows, how far it is on the first.
		title := wrapLines(t.Title, w-2-textWidth(right)-1)
		rows = append(rows, cardRow{mark: mark, markStyle: st, left: title[0], leftStyle: lk.text, right: right})
		if len(title) > 1 {
			rows = append(rows, cardRow{left: "  " + title[1], leftStyle: lk.text})
		}
		if bar >= 0 {
			rows = append(rows, cardRow{isBar: true, bar: bar})
		}
		if t.Detail != "" {
			detail := lk.muted
			if t.Waiting {
				detail = lk.wait
			}
			// Up to two rows, so a hint like "/answer t2" isn't cut.
			lines := wrapLines(t.ID+" · "+t.Detail, w)
			for _, l := range lines[:min(len(lines), 2)] {
				rows = append(rows, cardRow{left: l, leftStyle: detail})
			}
		}
	}
	if v.moreTasks != "" {
		rows = append(rows, cardRow{}, cardRow{left: v.moreTasks, leftStyle: lk.muted})
	}
	return rows
}

// card draws a rounded card on r, with title in its top edge and rows
// inside, as many as fit.
func (v *view) card(g *grid, r rect, title string, rows []cardRow) {
	lk := v.lk
	if r.w < 8 || r.h < 3 {
		return
	}
	border(g, r, lk.line)
	if title != "" {
		at := g.text(r.x+2, r.y, r.x+r.w-2, " ", lk.line)
		at = textIn(g, at, r.y, r.x+r.w-3, title, lk.cardTitle)
		g.text(at, r.y, r.x+r.w-2, " ", lk.line)
	}
	left, right := r.x+2, r.x+r.w-2
	for i, row := range rows {
		y := r.y + 1 + i
		if y >= r.y+r.h-1 {
			break
		}
		if row.isBar {
			thinBar(g, left+2, y, right-left-2, row.bar, lk)
			continue
		}
		x := left
		if row.mark != "" {
			x = g.text(x, y, right, row.mark, row.markStyle) + 1
		}
		end := right
		if row.right != "" {
			end = textRight(g, x, right, y, row.right, lk.muted) - 1
		}
		textIn(g, x, y, end, row.left, row.leftStyle)
	}
}

// thinBar draws a thin progress bar w cells wide from x on row y, done of
// the way (0 to 1).
func thinBar(g *grid, x, y, w int, done float64, lk looks) {
	n := int(min(max(done, 0), 1)*float64(w) + 0.5)
	for i := range w {
		if i < n {
			g.put(x+i, y, "━", 1, lk.name)
		} else {
			g.put(x+i, y, "─", 1, lk.line)
		}
	}
}

// selection is text marked with the mouse, from the cell where the drag
// started to where it is, in the conversation.
type selection struct {
	on, dragging   bool
	ax, ay, bx, by int
}

// ordered is the selection's start and end, in reading order.
func (s selection) ordered() (x0, y0, x1, y1 int) {
	if s.ay < s.by || s.ay == s.by && s.ax <= s.bx {
		return s.ax, s.ay, s.bx, s.by
	}
	return s.bx, s.by, s.ax, s.ay
}

// wheelRows is how many rows a turn of the wheel scrolls.
const wheelRows = 3

// copiedFor is how long the hints tell what was copied.
const copiedFor = 2 * time.Second

// mouse applies what the mouse did: the wheel scrolls, and a drag with the
// left button marks text in the conversation, copied when it ends.
func (v *view) mouse(m mouseEvent, t Terminal, s *Screen) {
	b := v.body
	inBody := m.x >= b.x && m.x < b.x+b.w && m.y >= b.y && m.y < b.y+b.h
	clamp := func(x, y int) (int, int) {
		return min(max(x, b.x), b.x+b.w-1), min(max(y, b.y), b.y+b.h-1)
	}
	switch {
	case m.button == wheelUp, m.button == wheelDown:
		rows := wheelRows
		if m.button == wheelDown {
			rows = -rows
		}
		v.convo.scrollBy(rows)
		v.sel = selection{} // what was marked moves away
	case m.button != 0:
	case m.release:
		if v.sel.dragging && v.sel.on {
			if text := v.selectedText(&v.fs.g); text != "" {
				copyText(t, text)
				v.copiedAt = time.Now()
				time.AfterFunc(copiedFor, func() { s.do(func(*view) {}) }) // to take the note away
			}
		}
		v.sel.dragging = false
	case m.drag:
		if v.sel.dragging {
			v.sel.bx, v.sel.by = clamp(m.x, m.y)
			v.sel.on = v.sel.bx != v.sel.ax || v.sel.by != v.sel.ay
		}
	case inBody:
		v.sel = selection{dragging: true, ax: m.x, ay: m.y, bx: m.x, by: m.y}
	default:
		v.sel = selection{}
	}
}

// selectedRange calls f for each row of the selection with the columns
// selected on it, [from, to).
func (v *view) selectedRange(f func(y, from, to int)) {
	x0, y0, x1, y1 := v.sel.ordered()
	left, right := v.body.x, v.body.x+v.body.w
	for y := y0; y <= y1; y++ {
		from, to := left, right
		if y == y0 {
			from = x0
		}
		if y == y1 {
			to = x1 + 1
		}
		f(y, from, to)
	}
}

// highlight draws the selection over what is on screen.
func (v *view) highlight(g *grid) {
	v.selectedRange(func(y, from, to int) {
		for x := from; x < min(to, g.W); x++ {
			c := *g.at(x, y)
			c.s = v.lk.selected
			g.set(x, y, c)
		}
	})
}

// boxRunes are the frames of the bubbles and the writing cursor, left out
// of what is copied.
const boxRunes = "│╭╮╰╯─▍"

// selectedText is the text selected on g, row by row, without the frames
// of the bubbles, the titles on them and the blanks around them.
func (v *view) selectedText(g *grid) string {
	var rows []string
	v.selectedRange(func(y, from, to int) {
		var b strings.Builder
		for x := from; x < min(to, g.W); x++ {
			c := g.at(x, y)
			switch {
			case onTopEdge(g, x, y):
			case c.w == 0:
			case c.text == "":
				b.WriteByte(' ')
			default:
				b.WriteString(c.text)
			}
		}
		row := strings.Trim(b.String(), " "+boxRunes)
		if row != "" {
			rows = append(rows, row)
		}
	})
	return strings.Join(rows, "\n")
}

// onTopEdge reports whether the cell at x, y is on the top edge of a
// bubble or a card: what is written there is its title, not its text.
func onTopEdge(g *grid, x, y int) bool {
	for left := x; left >= 0; left-- {
		switch g.at(left, y).text {
		case "╮":
			return left == x
		case "╭":
			return true
		}
	}
	return false
}

// shownAfter is how long an activity goes before it shows its time.
const shownAfter = 3 * time.Second

// since says d in whole seconds, and minutes past one: "12s", "2m 05s".
func since(d time.Duration) string {
	sec := int(d / time.Second)
	if sec < 60 {
		return fmt.Sprintf("%ds", sec)
	}
	return fmt.Sprintf("%dm %02ds", sec/60, sec%60)
}

// sizePoll is how often a terminal that doesn't tell when it changes size
// is asked for it.
const sizePoll = 500 * time.Millisecond
