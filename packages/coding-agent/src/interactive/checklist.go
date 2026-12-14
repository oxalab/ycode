package interactive

// checklist.go: a small multi-select used by the /presets editor for the
// tools / skills / extensions lists (ycode addition). Rows: an optional
// "inherit from base" row, then one checkbox per name. up/down move, space
// toggles, enter finishes, esc cancels (the draft is left untouched).
//
// Result semantics match Preset's pointer slices: inherit → nil; otherwise a
// non-nil list of the checked names in row order (possibly empty = "none").

import (
	"ycode/packages/coding-agent/src/core/tui/theme"
	"ycode/packages/tui"
	"ycode/packages/tui/components"
)

const checklistMaxVisible = 12

type checklist struct {
	*tui.Container
	th      *theme.Theme
	listBox *tui.Container

	hasInherit bool
	inherit    bool
	names      []string
	checked    map[string]bool
	cursor     int

	onDone   func(value *[]string)
	onCancel func()
	focused  bool
}

// newChecklist builds the component. current is the draft value (nil =
// inherit). baseValue is what inherit resolves to (nil = everything); it seeds
// the checkboxes while inheriting so leaving inherit starts from the base.
// hasInherit=false hides the inherit row (nil current then means "all").
func newChecklist(title string, names []string, current, baseValue *[]string, hasInherit bool,
	th *theme.Theme, onDone func(*[]string), onCancel func()) *checklist {
	cl := &checklist{
		Container:  &tui.Container{},
		th:         th,
		hasInherit: hasInherit,
		names:      append([]string{}, names...),
		checked:    map[string]bool{},
		onDone:     onDone,
		onCancel:   onCancel,
	}
	seed := current
	if current == nil {
		cl.inherit = hasInherit
		seed = baseValue
	}
	if seed == nil {
		for _, n := range cl.names {
			cl.checked[n] = true
		}
	} else {
		for _, n := range *seed {
			cl.checked[n] = true
		}
	}
	cl.AddChild(components.NewText(th.Bold(th.Fg("accent", title)), 0, 0, nil))
	cl.AddChild(components.NewSpacer(1))
	cl.listBox = &tui.Container{}
	cl.AddChild(cl.listBox)
	cl.AddChild(components.NewSpacer(1))
	cl.AddChild(components.NewText(th.Fg("dim", "  Space toggle · Enter done · Esc cancel"), 0, 0, nil))
	cl.refresh()
	return cl
}

func (cl *checklist) rowCount() int {
	if cl.hasInherit {
		return len(cl.names) + 1
	}
	return len(cl.names)
}

// nameAt maps a row to a name ("" for the inherit row).
func (cl *checklist) nameAt(row int) string {
	if cl.hasInherit {
		if row == 0 {
			return ""
		}
		return cl.names[row-1]
	}
	return cl.names[row]
}

func (cl *checklist) refresh() {
	cl.listBox.Clear()
	n := cl.rowCount()
	if n == 0 {
		cl.listBox.AddChild(components.NewText(cl.th.Fg("muted", "  (nothing installed)"), 0, 0, nil))
		return
	}
	start := max(0, cl.cursor-checklistMaxVisible/2)
	if maxStart := n - checklistMaxVisible; start > maxStart {
		start = max(0, maxStart)
	}
	end := min(n, start+checklistMaxVisible)
	for i := start; i < end; i++ {
		cl.listBox.AddChild(components.NewText(cl.renderRow(i), 0, 0, nil))
	}
}

func (cl *checklist) renderRow(row int) string {
	prefix := "  "
	if row == cl.cursor {
		prefix = "→ "
	}
	box := func(on bool) string {
		if on {
			return "☑"
		}
		return "☐"
	}
	name := cl.nameAt(row)
	if cl.hasInherit && row == 0 {
		body := prefix + box(cl.inherit) + " inherit from base"
		if cl.inherit {
			return cl.th.Fg("success", body)
		}
		return body
	}
	body := prefix + box(cl.checked[name]) + " " + name
	switch {
	case cl.inherit:
		return cl.th.Fg("dim", body)
	case cl.checked[name]:
		return cl.th.Fg("success", body)
	}
	return body
}

// toggle flips the row under the cursor. Toggling a name while inheriting
// switches to an explicit list (seeded from the base).
func (cl *checklist) toggle() {
	if cl.rowCount() == 0 {
		return
	}
	if cl.hasInherit && cl.cursor == 0 {
		cl.inherit = !cl.inherit
	} else {
		name := cl.nameAt(cl.cursor)
		cl.inherit = false
		cl.checked[name] = !cl.checked[name]
	}
	cl.refresh()
}

// value is the current result (nil = inherit).
func (cl *checklist) value() *[]string {
	if cl.inherit {
		return nil
	}
	out := []string{}
	for _, n := range cl.names {
		if cl.checked[n] {
			out = append(out, n)
		}
	}
	return &out
}

func (cl *checklist) HandleInput(data string) {
	kb := tui.GetKeybindings()
	n := cl.rowCount()
	switch {
	case kb.Matches(data, "tui.select.up"):
		if n > 0 {
			cl.cursor = (cl.cursor - 1 + n) % n
			cl.refresh()
		}
	case kb.Matches(data, "tui.select.down"):
		if n > 0 {
			cl.cursor = (cl.cursor + 1) % n
			cl.refresh()
		}
	case kb.Matches(data, "tui.select.confirm"):
		if cl.onDone != nil {
			cl.onDone(cl.value())
		}
	case kb.Matches(data, "tui.select.cancel"):
		if cl.onCancel != nil {
			cl.onCancel()
		}
	case data == " ":
		cl.toggle()
	}
}

func (cl *checklist) Focused() bool     { return cl.focused }
func (cl *checklist) SetFocused(f bool) { cl.focused = f }
