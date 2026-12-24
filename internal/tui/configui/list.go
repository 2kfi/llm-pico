package configui

import (
	"fmt"
	"os"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/huh"
	"github.com/charmbracelet/lipgloss"
	"github.com/mattn/go-runewidth"
)

type choiceListOption struct {
	label string
	value string
}

// choiceListModel owns the long-menu viewport instead of relying on Huh's
// single-select viewport, whose height adjustment can pin the selected item
// to the top of the list on every update.
type choiceListModel struct {
	title       string
	description string
	options     []choiceListOption
	filtered    []int

	filter    string
	filtering bool
	cursor    int
	offset    int
	width     int
	height    int

	choice    string
	confirmed bool
}

func runChoiceList(title, description string, options []huh.Option[string]) (string, error) {
	model := &choiceListModel{
		title:       title,
		description: description,
		filtering:   true,
		width:       80,
		height:      24,
		options:     make([]choiceListOption, 0, len(options)),
	}
	for _, option := range options {
		model.options = append(model.options, choiceListOption{
			label: option.Key,
			value: option.Value,
		})
	}
	model.refreshFilter()

	program := tea.NewProgram(model, tea.WithOutput(os.Stderr), tea.WithReportFocus())
	final, err := program.Run()
	if err != nil {
		return "", fmt.Errorf("run selection list: %w", err)
	}
	result, ok := final.(*choiceListModel)
	if !ok || !result.confirmed {
		return "", ErrCanceled
	}
	return result.choice, nil
}

func (m *choiceListModel) Init() tea.Cmd {
	return nil
}

func (m *choiceListModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.keepCursorVisible()
	case tea.KeyMsg:
		switch msg.String() {
		case "esc", "ctrl+c":
			return m, tea.Quit
		case "enter":
			if m.filtering {
				m.filtering = false
				m.keepCursorVisible()
				return m, nil
			}
			if len(m.filtered) == 0 {
				return m, nil
			}
			m.choice = m.options[m.filtered[m.cursor]].value
			m.confirmed = true
			return m, tea.Quit
		case "up":
			m.moveCursor(-1)
			return m, nil
		case "down":
			m.moveCursor(1)
			return m, nil
		case "pgup":
			m.moveCursor(-m.visibleRows())
			return m, nil
		case "pgdown":
			m.moveCursor(m.visibleRows())
			return m, nil
		case "home":
			m.cursor = 0
			m.keepCursorVisible()
			return m, nil
		case "end":
			if len(m.filtered) > 0 {
				m.cursor = len(m.filtered) - 1
			}
			m.keepCursorVisible()
			return m, nil
		case "backspace", "ctrl+h":
			m.removeLastFilterRune()
			return m, nil
		case "ctrl+u":
			m.filter = ""
			m.filtering = true
			m.refreshFilter()
			return m, nil
		case "/":
			m.filtering = true
			return m, nil
		}

		if msg.Type == tea.KeyRunes && len(msg.Runes) > 0 {
			m.filtering = true
			m.filter += string(msg.Runes)
			m.refreshFilter()
		}
	}
	return m, nil
}

func (m *choiceListModel) View() string {
	width := m.renderWidth()
	height := m.renderHeight()

	header := m.headerView()
	visible := m.visibleRows()
	lines := []string{header}
	if len(m.filtered) == 0 {
		lines = append(lines, lipgloss.NewStyle().Faint(true).Render("No matching options."))
	} else {
		end := min(m.offset+visible, len(m.filtered))
		for i := m.offset; i < end; i++ {
			option := m.options[m.filtered[i]]
			label := runewidth.Truncate(option.label, max(1, width-3), "…")
			if i == m.cursor {
				lines = append(lines, lipgloss.NewStyle().Bold(true).Render("> "+label))
			} else {
				lines = append(lines, "  "+label)
			}
		}
	}

	rangeLabel := "0 options"
	if len(m.filtered) > 0 {
		first := m.offset + 1
		last := min(m.offset+visible, len(m.filtered))
		rangeLabel = fmt.Sprintf("%d–%d of %d", first, last, len(m.filtered))
	}
	help := rangeLabel + " · ↑/↓ move · PgUp/PgDn page · Home/End · Enter select · Esc back · Ctrl+U clear"
	lines = append(lines, lipgloss.NewStyle().Faint(true).Render(runewidth.Truncate(help, width, "…")))
	view := strings.Join(lines, "\n")
	// Keep rendering bounded even when a terminal is resized to a tiny height.
	if lipgloss.Height(view) > height {
		rendered := strings.Split(view, "\n")
		view = strings.Join(rendered[:height], "\n")
	}
	return view
}

func (m *choiceListModel) refreshFilter() {
	m.filtered = m.filtered[:0]
	query := strings.ToLower(m.filter)
	for i, option := range m.options {
		if query == "" || strings.Contains(strings.ToLower(option.label), query) {
			m.filtered = append(m.filtered, i)
		}
	}
	m.cursor, m.offset = 0, 0
	m.keepCursorVisible()
}

func (m *choiceListModel) removeLastFilterRune() {
	runes := []rune(m.filter)
	if len(runes) == 0 {
		return
	}
	m.filter = string(runes[:len(runes)-1])
	m.filtering = true
	m.refreshFilter()
}

func (m *choiceListModel) moveCursor(delta int) {
	if len(m.filtered) == 0 {
		return
	}
	m.cursor = max(0, min(m.cursor+delta, len(m.filtered)-1))
	m.keepCursorVisible()
}

func (m *choiceListModel) keepCursorVisible() {
	if len(m.filtered) == 0 {
		m.cursor, m.offset = 0, 0
		return
	}
	m.cursor = max(0, min(m.cursor, len(m.filtered)-1))
	visible := m.visibleRows()
	if m.cursor < m.offset {
		m.offset = m.cursor
	}
	if m.cursor >= m.offset+visible {
		m.offset = m.cursor - visible + 1
	}
	maxOffset := max(0, len(m.filtered)-visible)
	m.offset = max(0, min(m.offset, maxOffset))
}

func (m *choiceListModel) headerView() string {
	width := m.renderWidth()
	parts := []string{
		lipgloss.NewStyle().Bold(true).Render(runewidth.Truncate(m.title, width, "…")),
	}
	if strings.TrimSpace(m.description) != "" && m.renderHeight() >= 8 {
		description := lipgloss.NewStyle().Width(width).Render(m.description)
		descLines := strings.Split(description, "\n")
		if len(descLines) > 2 {
			descLines = descLines[:2]
			descLines[1] = runewidth.Truncate(descLines[1], max(1, width-1), "…")
		}
		parts = append(parts, strings.Join(descLines, "\n"))
	}
	if m.renderHeight() >= 3 {
		parts = append(parts, runewidth.Truncate(m.searchLine(), width, "…"))
	}
	return strings.Join(parts, "\n")
}

func (m *choiceListModel) searchLine() string {
	if m.filtering {
		return "Search: " + m.filter + "  (Enter to browse)"
	}
	if m.filter != "" {
		return "Filter: " + m.filter + "  (type to refine, Ctrl+U to clear)"
	}
	return "Filter: (type to search)"
}

func (m *choiceListModel) visibleRows() int {
	visible := m.renderHeight() - lipgloss.Height(m.headerView()) - 1
	return max(1, visible)
}

func (m *choiceListModel) renderWidth() int {
	if m.width < 12 {
		return 12
	}
	return m.width
}

func (m *choiceListModel) renderHeight() int {
	if m.height <= 0 {
		return 24
	}
	return m.height
}
