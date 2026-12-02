package flow

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"sync/atomic"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/dom"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"

	"github.com/zchee/gcloud-auth-automation/internal/authurl"
	"github.com/zchee/gcloud-auth-automation/internal/diag"
)

// Default timings of the driver.
const (
	DefaultPollInterval  = 250 * time.Millisecond
	DefaultStuckAfter    = 30 * time.Second
	DefaultNoChangeAfter = 15 * time.Second
	DefaultSettleTimeout = 5 * time.Second
)

const (
	// maxDrift is how far, in CSS pixels, the click point may move between
	// the mouse move and the recomputation before the element counts as
	// moved.
	maxDrift = 2
	// hoverWait is the pause between the mouse move and the recomputation.
	hoverWait = 100 * time.Millisecond
	// pressMargin is the least time that must be left before the overall
	// deadline for the press to be sent, so that the deadline cannot cut off
	// the press call and leave its outcome unknown.
	pressMargin = 2 * time.Second
	// worldName names the isolated world in which the driver inspects nodes;
	// the page's own scripts cannot see it.
	worldName = "gcloud-login"
	// maxFailedReads is how many reads of the tab in a row may fail before the
	// tab counts as lost, when the browser cannot even list its tabs. A single
	// failed read is retried on the next tick.
	maxFailedReads = 3
)

// Config configures a Driver.
type Config struct {
	// ExpectHost is the host:port of the sign-in pages: GoogleHost in
	// production.
	ExpectHost string
	// RedirectHost is the host:port of gcloud's loopback listener.
	RedirectHost string
	// Account is the email address whose row is clicked on the chooser.
	Account string
	// Say prints one line. It receives fixed texts, numbers and URLs
	// reduced by authurl.Redact only.
	Say func(format string, args ...any)
	// Reached, when not nil, is set as soon as a read of the tab sees it at
	// StateDone, by the driver and by Watch alike. Watch reports no loss once
	// it is set, so that closing the tab after such a read never aborts the
	// login, whichever of the two read it. A tab closed after it reached
	// gcloud's page but before any read saw it there still counts as lost.
	Reached *atomic.Bool

	// PollInterval, StuckAfter, NoChangeAfter and SettleTimeout default to
	// the Default values when zero.
	PollInterval  time.Duration
	StuckAfter    time.Duration
	NoChangeAfter time.Duration
	SettleTimeout time.Duration
}

// Result says what the driver did.
type Result struct {
	// AccountClicked is true when the press on the account row was
	// acknowledged by the browser.
	AccountClicked bool
	// AllowClicked is true when the press on "Allow" was acknowledged.
	AllowClicked bool
	// WaitedForHuman is true when a sign-in challenge was shown.
	WaitedForHuman bool
	// HandedOver is true when the driver handed the tab to the human: it
	// stopped on a page it does not know, refused or could not finish a
	// click, or saw no change after a click. After that it clicks nothing.
	HandedOver bool
	// TabLost is true when the tab this run created is gone, or the browser
	// connection is: the tab is no longer in the browser's list of tabs, or
	// maxFailedReads reads of it failed in a row.
	TabLost bool
	// Done is true when the tab reached gcloud's listener or success page.
	Done bool
}

// Driver drives one tab.
type Driver struct {
	cfg        Config
	accountSel string
	tab        *Tab
	world      isolatedWorld
	res        Result
}

// NewDriver returns a driver for tab. The account must be a plain email.
func NewDriver(cfg Config, tab *Tab) (*Driver, error) {
	sel, err := AccountSelector(cfg.Account)
	if err != nil {
		return nil, err
	}
	if cfg.Say == nil {
		cfg.Say = func(string, ...any) {}
	}
	cfg.PollInterval = cmpOr(cfg.PollInterval, DefaultPollInterval)
	cfg.StuckAfter = cmpOr(cfg.StuckAfter, DefaultStuckAfter)
	cfg.NoChangeAfter = cmpOr(cfg.NoChangeAfter, DefaultNoChangeAfter)
	cfg.SettleTimeout = cmpOr(cfg.SettleTimeout, DefaultSettleTimeout)
	return &Driver{cfg: cfg, accountSel: sel, tab: tab}, nil
}

func cmpOr(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

// Run drives the tab until it reaches StateDone, the tab is lost, or ctx
// ends; the caller ends ctx when gcloud exits, on a signal or at the overall
// deadline. After ctx ends, Run reads the tab URL once more, so that a
// redirect that committed at the last moment counts as done.
//
// It clicks the account row once per run on the chooser, "Allow" once per run
// on the consent page, and nothing anywhere else. Once it has handed the tab
// to the human it clicks nothing more for the rest of the run, whatever page
// follows; a sign-in challenge is not a hand-over. It never types, never sends
// a key, never navigates the tab and never touches another tab.
func (d *Driver) Run(ctx context.Context) Result {
	var (
		last       string // host and escaped path of the previous tick
		lastState  State
		since      time.Time // when last was first seen
		stuckSaid  bool
		clicked    = map[State]bool{}
		clickedDoc *url.URL // the page of the last click while it stays
		clickedAt  time.Time
		failures   int // failed reads of the tab in a row
	)
	for {
		if ctx.Err() != nil {
			d.final()
			return d.res
		}
		u, err := d.tab.URL(ctx)
		if err != nil {
			listed, lerr := d.tab.Listed(ctx)
			// Whether the run ended is decided by ctx alone: a dropped
			// connection makes the calls fail with context errors as well.
			if ctx.Err() != nil {
				d.final()
				return d.res
			}
			failures++
			if tabLost(failures, listed, lerr) {
				d.res.TabLost = true
				return d.res
			}
			_ = sleep(ctx, d.cfg.PollInterval)
			continue
		}
		failures = 0
		st := Classify(d.cfg.ExpectHost, d.cfg.RedirectHost, u)
		if st == StateDone {
			// Recorded before anything is printed, so that a close of the tab
			// that Watch sees in the meantime is not reported as a loss.
			d.reached()
		}
		// A change is detected on host and escaped path; only the redacted
		// form, which is the host alone for a loopback page, is printed.
		hp := authurl.Redact(u)
		now := time.Now()
		if key := u.Host + u.EscapedPath(); key != last || st != lastState {
			d.cfg.Say("page: %s (%s)", st, hp)
			last, since, stuckSaid = key, now, false
		}
		if clickedDoc != nil && !sameDoc(clickedDoc, u) {
			clickedDoc = nil
		}

		switch st {
		case StateDone:
			d.cfg.Say("the login reached gcloud; the driver stops")
			return d.res
		case StateHumanWait:
			d.res.WaitedForHuman = true
			if lastState != StateHumanWait {
				d.front(ctx)
				d.cfg.Say("waiting for you in Chrome: sign-in challenge")
			}
		case StateChooser, StateConsent:
			switch {
			case d.res.HandedOver:
			case !clicked[st]:
				clicked[st] = true
				if d.click(ctx, st, u) {
					clickedDoc, clickedAt = u, time.Now()
				}
			case clickedDoc != nil && time.Since(clickedAt) >= d.cfg.NoChangeAfter:
				d.front(ctx)
				d.cfg.Say("no change after the click; finish in the browser")
				d.res.HandedOver = true
			}
		case StateOther:
			if !d.res.HandedOver && !stuckSaid && now.Sub(since) >= d.cfg.StuckAfter {
				d.front(ctx)
				d.cfg.Say("stopped at %s; finish in the browser", hp)
				stuckSaid = true
				d.res.HandedOver = true
			}
		}
		lastState = st
		if sleep(ctx, d.cfg.PollInterval) != nil {
			continue
		}
	}
}

// reached records that the tab is at StateDone.
func (d *Driver) reached() {
	d.res.Done = true
	if d.cfg.Reached != nil {
		d.cfg.Reached.Store(true)
	}
}

// Watch reads the tab id through the browser connection bctx every
// cfg.PollInterval until ctx ends, and reports whether the tab was lost by
// the driver's rule: the tab is not in a list of the browser's tabs that could
// be read, or maxFailedReads reads of it failed in a row. It needs no session
// with the tab, so it also watches a tab the program could not attach to. Once
// the tab is at StateDone, or cfg.Reached is set, it reports no loss: the human
// may close gcloud's page while gcloud finishes.
func Watch(ctx, bctx context.Context, id target.ID, cfg Config) bool {
	t := &Tab{bctx: bctx, id: id}
	interval := cmpOr(cfg.PollInterval, DefaultPollInterval)
	done := func() bool { return cfg.Reached != nil && cfg.Reached.Load() }
	failures := 0
	for ctx.Err() == nil && !done() {
		u, err := t.URL(ctx)
		if err != nil {
			listed, lerr := t.Listed(ctx)
			if ctx.Err() != nil {
				return false
			}
			failures++
			if tabLost(failures, listed, lerr) {
				return !done()
			}
			_ = sleep(ctx, interval)
			continue
		}
		failures = 0
		if Classify(cfg.ExpectHost, cfg.RedirectHost, u) == StateDone {
			if cfg.Reached != nil {
				cfg.Reached.Store(true)
			}
			return false
		}
		_ = sleep(ctx, interval)
	}
	return false
}

// tabLost reports whether the tab counts as lost after failures failed reads
// in a row, given the outcome of listing the browser's tabs: listed says
// whether the tab was in the list, and listErr whether the list could be read
// at all.
func tabLost(failures int, listed bool, listErr error) bool {
	return (listErr == nil && !listed) || failures >= maxFailedReads
}

// final reads the tab URL once more after the run context ended.
func (d *Driver) final() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	u, err := d.tab.URL(ctx)
	if err == nil && Classify(d.cfg.ExpectHost, d.cfg.RedirectHost, u) == StateDone {
		d.reached()
	}
}

// front brings the tab to the front; a failure is reported and otherwise
// ignored, because the human can still find the tab.
func (d *Driver) front(ctx context.Context) {
	if err := d.tab.BringToFront(ctx); err != nil && ctx.Err() == nil {
		d.cfg.Say("%s", err.Error())
	}
}

// click clicks the single visible element that the selector of st matches on
// the page before, which was classified as st. The steps run in a fixed
// order: bring the tab to the front, resolve the selector and inspect every
// match, scroll into view, compute the click point, move the mouse there,
// wait, recompute the point and require that it did not move, hit-test the
// point, re-check the tab and its URL, check the deadline, press, release.
// Any failed step refuses the click with one line and hands the tab to the
// human, unless ctx ended; the click is not retried. It records the outcome in
// the result and reports whether the press was acknowledged.
func (d *Driver) click(ctx context.Context, st State, before *url.URL) bool {
	kind, sel := "account row", d.accountSel
	if st == StateConsent {
		kind, sel = "allow button", AllowSelector
	}
	refuse := func(reason string) bool {
		if ctx.Err() == nil {
			d.cfg.Say("%s: not clicking: %s; finish in the browser", kind, reason)
			d.res.HandedOver = true
		}
		return false
	}
	d.front(ctx)

	// Wait a bounded time for the page to render the element. This waits
	// for presence before the single click; it is not a retry of a click.
	var (
		nodes    []*chromedp.Node
		checks   []nodeCheck
		complete bool
		err      error
		idx      = -1
		visible  int
	)
	settle := time.Now().Add(d.cfg.SettleTimeout)
	for {
		nodes, checks, complete, err = d.query(ctx, sel)
		if err == nil && complete {
			idx, visible = onlyVisible(checks)
		}
		if err != nil || idx >= 0 || time.Now().After(settle) || sleep(ctx, d.cfg.PollInterval) != nil {
			break
		}
	}
	switch {
	case ctx.Err() != nil:
		return false
	case err != nil:
		return refuse("the selector query failed" + diag.Describe(err))
	case !complete:
		return refuse("could not inspect every matched element")
	case idx < 0:
		return refuse(fmt.Sprintf("%d element(s) matched, %d visible; need exactly one visible", len(nodes), visible))
	}
	node := nodes[idx]

	if err := d.scrollIntoView(ctx, node); err != nil {
		return refuse("scrolling into view failed" + diag.Describe(err))
	}
	x1, y1, inside, err := d.clickPoint(ctx, node)
	switch {
	case err != nil:
		return refuse("computing the click point failed" + diag.Describe(err))
	case !inside:
		return refuse("the click point is outside the element box")
	}

	// Hovering can make a page move or replace the element, so the pointer
	// goes to the point first and the point is computed again afterwards.
	mctx, cancel := linked(ctx, d.tab.ctx, callTimeout)
	err = chromedp.Do(mctx, chromedp.MouseEvent(chromedp.MouseMoved, x1, y1))
	cancel()
	if err != nil {
		return refuse("moving the mouse failed" + diag.Describe(err))
	}
	if sleep(ctx, hoverWait) != nil {
		return false
	}
	x, y, inside, err := d.clickPoint(ctx, node)
	switch {
	case err != nil:
		return refuse("recomputing the click point failed" + diag.Describe(err))
	case drifted(x1, y1, x, y):
		return refuse("the element moved")
	case !inside:
		return refuse("the click point is outside the element box")
	}

	// A click that lands on an overlay or an extension's element looks the
	// same as a click the page ignored, unless the target is checked first.
	hit, err := d.hitTest(ctx, node, x, y)
	switch {
	case err != nil:
		return refuse("the hit test failed" + diag.Describe(err))
	case !rendered(hit.Visibility, hit.Display):
		return refuse("the element is not rendered")
	case hit.Hit != "self" && hit.Hit != "descendant":
		return refuse("another element is at the click point")
	}

	// The page may have moved on while the element was looked up. Only the
	// local deadline check runs between this check and the press.
	now, err := d.tab.URL(ctx)
	switch {
	case err != nil:
		return refuse("the tab cannot be re-checked" + diag.Describe(err))
	case !sameDoc(before, now):
		return refuse("the page changed before the click")
	}
	if ctx.Err() != nil {
		return false
	}
	if deadline, ok := ctx.Deadline(); ok && !enoughTime(time.Now(), deadline, pressMargin) {
		return refuse("too close to the overall deadline")
	}

	pctx, cancel := linked(ctx, d.tab.ctx, callTimeout)
	perr := chromedp.Do(pctx, chromedp.MouseEvent(chromedp.MousePressed, x, y, chromedp.ButtonLeft, chromedp.ClickCount(1)))
	cancel()
	// The press may have reached the page even when its answer did not, so
	// the release is always sent once the press was, on a time limit of its
	// own that does not end with ctx: no button is left held.
	rctx, cancel := context.WithTimeout(d.tab.ctx, callTimeout)
	rerr := chromedp.Do(rctx, chromedp.MouseEvent(chromedp.MouseReleased, x, y, chromedp.ButtonLeft, chromedp.ClickCount(1)))
	cancel()
	switch {
	case interrupted(perr):
		d.cfg.Say("%s: press outcome unknown, interrupted during dispatch", kind)
	case perr != nil:
		d.cfg.Say("%s: dispatching the press failed%s; finish in the browser", kind, diag.Describe(perr))
	case rerr != nil:
		d.cfg.Say("%s: press sent, dispatching the release failed%s; finish in the browser", kind, diag.Describe(rerr))
	default:
		d.cfg.Say("%s: clicked", kind)
	}
	return d.pressed(st, perr, rerr)
}

// pressed records in the result a press on the page st whose dispatch ended
// with perr and whose release ended with rerr, and reports whether the press
// was acknowledged. A press that failed or has an unknown outcome, and an
// acknowledged press whose release failed, hand the tab to the human: the
// page may have taken the click, or the button may still be held, so no
// further click is safe in this run.
func (d *Driver) pressed(st State, perr, rerr error) bool {
	if perr == nil {
		if st == StateChooser {
			d.res.AccountClicked = true
		} else {
			d.res.AllowClicked = true
		}
	}
	if perr != nil || rerr != nil {
		d.res.HandedOver = true
	}
	return perr == nil
}

// nodeCheck is what the isolated world reports about one matched element:
// its bounding box size and its own computed visibility and display.
type nodeCheck struct {
	W          float64 `json:"w"`
	H          float64 `json:"h"`
	Visibility string  `json:"visibility"`
	Display    string  `json:"display"`
}

// visible reports whether the element has a non-empty box and is rendered.
func (c nodeCheck) visible() bool {
	return c.W > 0 && c.H > 0 && rendered(c.Visibility, c.Display)
}

// rendered reports whether computed visibility and display values let an
// element be seen.
func rendered(visibility, display string) bool {
	return visibility != "hidden" && visibility != "collapse" && display != "none"
}

// onlyVisible returns the number of visible elements in checks and, when
// exactly one is visible, its index; otherwise the index is -1.
func onlyVisible(checks []nodeCheck) (idx, visible int) {
	idx = -1
	for i, c := range checks {
		if c.visible() {
			visible++
			idx = i
		}
	}
	if visible != 1 {
		idx = -1
	}
	return idx, visible
}

// drifted reports whether (x2, y2) lies more than maxDrift from (x1, y1).
func drifted(x1, y1, x2, y2 float64) bool {
	return math.Hypot(x2-x1, y2-y1) > maxDrift
}

// enoughTime reports whether at least margin is left between now and
// deadline.
func enoughTime(now, deadline time.Time, margin time.Duration) bool {
	return deadline.Sub(now) >= margin
}

// quadCenter returns the centre of a quad given as x, y pairs.
func quadCenter(q dom.Quad) (x, y float64, ok bool) {
	if len(q) < 8 || len(q)%2 != 0 {
		return 0, 0, false
	}
	for i := 0; i < len(q); i += 2 {
		x += q[i]
		y += q[i+1]
	}
	n := float64(len(q) / 2)
	return x / n, y / n, true
}

// inQuad reports whether (x, y) lies within the bounding rectangle of q.
func inQuad(q dom.Quad, x, y float64) bool {
	if len(q) < 8 {
		return false
	}
	minX, maxX, minY, maxY := q[0], q[0], q[1], q[1]
	for i := 0; i < len(q); i += 2 {
		minX, maxX = min(minX, q[i]), max(maxX, q[i])
		minY, maxY = min(minY, q[i+1]), max(maxY, q[i+1])
	}
	return x >= minX && x <= maxX && y >= minY && y <= maxY
}

// inspectJS runs in the isolated world with this bound to a matched element
// and reads its bounding box and its own computed visibility and display.
const inspectJS = `function() {
  const r = this.getBoundingClientRect();
  const cs = getComputedStyle(this);
  return {w: r.width, h: r.height, visibility: cs.visibility, display: cs.display};
}`

// query returns the elements that match sel and, for each, what inspectJS
// read in the isolated world. complete is false when an element could not be
// resolved into that world or inspected; checks then holds only the elements
// that were read.
func (d *Driver) query(ctx context.Context, sel string) (nodes []*chromedp.Node, checks []nodeCheck, complete bool, err error) {
	qctx, cancel := linked(ctx, d.tab.ctx, 3*time.Second)
	defer cancel()
	nodes, err = chromedp.Run(qctx, chromedp.QueryAfter(chromedp.CSSAll(sel), func(ctx context.Context, t *chromedp.Target, nodes []*chromedp.Node) ([]*chromedp.Node, error) {
		complete = true
		if len(nodes) == 0 {
			return nodes, nil
		}
		id, err := d.ensureWorld(ctx, t)
		if err != nil {
			d.world = isolatedWorld{}
			complete = false
			return nodes, nil
		}
		// Best effort: the handles live in the driver's own world only.
		defer func() {
			_, _ = cdp.Call(ctx, t, runtime.ReleaseObjectGroup, runtime.ReleaseObjectGroupParams{ObjectGroup: worldName})
		}()
		for _, node := range nodes {
			c, err := callOnNode[*nodeCheck](ctx, t, id, node, inspectJS)
			if err != nil || c == nil {
				// The world may belong to a document that is gone.
				d.world = isolatedWorld{}
				complete = false
				continue
			}
			checks = append(checks, *c)
		}
		return nodes, nil
	}, chromedp.AtLeast(0)))
	if err != nil {
		return nil, nil, false, err
	}
	return nodes, checks, complete, nil
}

// callOnNode resolves node into the isolated world id and calls fn on it.
func callOnNode[T any](ctx context.Context, t *chromedp.Target, id runtime.ExecutionContextID, node *chromedp.Node, fn string, args ...any) (T, error) {
	var zero T
	obj, err := cdp.Call(ctx, t, dom.ResolveNode, dom.ResolveNodeParams{NodeID: node.NodeID, ExecutionContextID: id, ObjectGroup: worldName})
	if err != nil {
		return zero, err
	}
	if obj.Object == nil || obj.Object.ObjectID == "" {
		return zero, errors.New("the element did not resolve")
	}
	return chromedp.CallFunctionOn[T](fn, func(p *runtime.CallFunctionOnParams) {
		p.ObjectID = obj.Object.ObjectID
	}, args...)(ctx, t)
}

// scrollIntoView scrolls the element into view if it is not.
func (d *Driver) scrollIntoView(ctx context.Context, node *chromedp.Node) error {
	sctx, cancel := linked(ctx, d.tab.ctx, callTimeout)
	defer cancel()
	return chromedp.Do(sctx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		_, err := cdp.Call(ctx, t, dom.ScrollIntoViewIfNeeded, dom.ScrollIntoViewIfNeededParams{NodeID: node.NodeID})
		return err
	}))
}

// clickPoint returns the centre of the element's first content quad and
// whether that point lies inside its border box. It does not scroll.
func (d *Driver) clickPoint(ctx context.Context, node *chromedp.Node) (x, y float64, inside bool, err error) {
	cctx, cancel := linked(ctx, d.tab.ctx, callTimeout)
	defer cancel()
	err = chromedp.Do(cctx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		quads, err := cdp.Call(ctx, t, dom.GetContentQuads, dom.GetContentQuadsParams{NodeID: node.NodeID})
		if err != nil {
			return err
		}
		if len(quads.Quads) == 0 {
			return errors.New("no content quad")
		}
		var ok bool
		if x, y, ok = quadCenter(quads.Quads[0]); !ok {
			return errors.New("no content quad")
		}
		box, err := cdp.Call(ctx, t, dom.GetBoxModel, dom.GetBoxModelParams{NodeID: node.NodeID})
		if err != nil {
			return err
		}
		if box.Model == nil {
			return errors.New("no box model")
		}
		inside = inQuad(box.Model.Border, x, y)
		return nil
	}))
	return x, y, inside, err
}

// hitTestJS runs in the isolated world with this bound to the candidate
// element. It reports the element's own computed visibility and display, and
// whether the topmost element at (x, y) is the element, one of its
// descendants, or something else, such as an overlay. An element inside a
// shadow tree is tested against its own root, where the hit is not
// retargeted to the shadow host.
const hitTestJS = `function(x, y) {
  const cs = getComputedStyle(this);
  const root = this.getRootNode();
  const at = (root && typeof root.elementFromPoint === 'function' ? root : document).elementFromPoint(x, y);
  let hit = 'other';
  if (at === this) hit = 'self';
  else if (at && this.contains(at)) hit = 'descendant';
  return {visibility: cs.visibility, display: cs.display, hit};
}`

type hitResult struct {
	Visibility string `json:"visibility"`
	Display    string `json:"display"`
	Hit        string `json:"hit"`
}

// hitTest runs hitTestJS on the element at (x, y) in the isolated world. No
// script runs in the page's main world.
func (d *Driver) hitTest(ctx context.Context, node *chromedp.Node, x, y float64) (*hitResult, error) {
	hctx, cancel := linked(ctx, d.tab.ctx, callTimeout)
	defer cancel()
	res, err := chromedp.Run(hctx, func(ctx context.Context, t *chromedp.Target) (*hitResult, error) {
		id, err := d.ensureWorld(ctx, t)
		if err != nil {
			return nil, err
		}
		// Best effort: the handle lives in the driver's own world only.
		defer func() {
			_, _ = cdp.Call(ctx, t, runtime.ReleaseObjectGroup, runtime.ReleaseObjectGroupParams{ObjectGroup: worldName})
		}()
		return callOnNode[*hitResult](ctx, t, id, node, hitTestJS, x, y)
	})
	if err != nil {
		d.world = isolatedWorld{}
		return nil, err
	}
	if res == nil {
		return nil, errors.New("no hit test result")
	}
	return res, nil
}

// isolatedWorld caches one isolated world per document of the top frame.
type isolatedWorld struct {
	frame  cdp.FrameID
	loader cdp.LoaderID
	id     runtime.ExecutionContextID
}

// ensureWorld returns the isolated world of the top frame's current
// document, creating it with Page.createIsolatedWorld when the document
// changed. The world shares the DOM with the page but not its JavaScript
// globals, and it does not depend on the Runtime domain.
func (d *Driver) ensureWorld(ctx context.Context, t *chromedp.Target) (runtime.ExecutionContextID, error) {
	tree, err := cdp.Call(ctx, t, page.GetFrameTree, cdp.Empty{})
	if err != nil {
		return 0, err
	}
	f := tree.FrameTree.Frame
	if d.world.id == 0 || d.world.frame != f.ID || d.world.loader != f.LoaderID {
		w, err := cdp.Call(ctx, t, page.CreateIsolatedWorld, page.CreateIsolatedWorldParams{FrameID: f.ID, WorldName: worldName})
		if err != nil {
			return 0, err
		}
		d.world = isolatedWorld{frame: f.ID, loader: f.LoaderID, id: w.ExecutionContextID}
	}
	return d.world.id, nil
}

// sleep waits for d or until ctx is done.
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
