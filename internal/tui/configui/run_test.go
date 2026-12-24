package configui

import (
	"fmt"
	"testing"

	"github.com/arkan/llm-pico/internal/config"
	tea "github.com/charmbracelet/bubbletea"
)

func TestValidateModelName(t *testing.T) {
	ed := &config.Editable{
		Models: []config.ModelDef{
			{Name: "existing"},
			{Name: "being-edited"},
		},
	}

	tests := []struct {
		name        string
		candidate   string
		editingName string
		wantErr     bool
	}{
		{name: "new unique name", candidate: "new-model"},
		{name: "trimmed unique name", candidate: " new-model "},
		{name: "keep current name", candidate: "being-edited", editingName: "being-edited"},
		{name: "reject existing name", candidate: "existing", editingName: "different", wantErr: true},
		{name: "reject rename over another model", candidate: "existing", editingName: "being-edited", wantErr: true},
		{name: "reject blank name", candidate: "  ", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateModelName(ed, tt.candidate, tt.editingName)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateModelName(%q, %q) error = %v, wantErr %v", tt.candidate, tt.editingName, err, tt.wantErr)
			}
		})
	}
}

func TestChoiceListModelFilter(t *testing.T) {
	model := &choiceListModel{
		options: []choiceListOption{
			{label: "gpt-4o", value: "gpt-4o"},
			{label: "claude-sonnet", value: "claude-sonnet"},
			{label: "gpt-4.1", value: "gpt-4.1"},
		},
		width:  80,
		height: 24,
	}
	model.refreshFilter()

	model.filter = "GPT"
	model.refreshFilter()

	if len(model.filtered) != 2 {
		t.Fatalf("expected 2 case-insensitive matches, got %d", len(model.filtered))
	}
	if got := model.options[model.filtered[0]].value; got != "gpt-4o" {
		t.Fatalf("first filtered value = %q, want gpt-4o", got)
	}
	if model.cursor != 0 || model.offset != 0 {
		t.Fatalf("filter should reset cursor and offset, got cursor=%d offset=%d", model.cursor, model.offset)
	}
}

func TestChoiceListModelScrollsAndAdaptsToResize(t *testing.T) {
	model := &choiceListModel{
		title:       "Configured Models",
		description: "Search configured models and select one to edit.",
		width:       50,
		height:      9,
	}
	for i := 0; i < 40; i++ {
		model.options = append(model.options, choiceListOption{
			label: fmt.Sprintf("model-%02d", i),
			value: fmt.Sprintf("model-%02d", i),
		})
	}
	model.refreshFilter()

	for i := 0; i < 25; i++ {
		model.moveCursor(1)
	}
	visible := model.visibleRows()
	if model.offset == 0 {
		t.Fatal("expected the viewport to advance when the cursor moves beyond the visible rows")
	}
	if model.cursor < model.offset || model.cursor >= model.offset+visible {
		t.Fatalf("cursor %d is outside viewport [%d, %d)", model.cursor, model.offset, model.offset+visible)
	}

	oldOffset := model.offset
	model.Update(tea.WindowSizeMsg{Width: 70, Height: 20})
	if model.width != 70 || model.height != 20 {
		t.Fatalf("resize dimensions = %dx%d, want 70x20", model.width, model.height)
	}
	if model.offset > oldOffset {
		t.Fatalf("larger terminal should not move the viewport down: old offset=%d, new offset=%d", oldOffset, model.offset)
	}
	if model.cursor < model.offset || model.cursor >= model.offset+model.visibleRows() {
		t.Fatalf("cursor %d is outside resized viewport starting at %d", model.cursor, model.offset)
	}
}

func TestChoiceListModelPageNavigation(t *testing.T) {
	model := &choiceListModel{title: "Models", width: 80, height: 8}
	for i := 0; i < 30; i++ {
		model.options = append(model.options, choiceListOption{
			label: fmt.Sprintf("model-%02d", i),
			value: fmt.Sprintf("model-%02d", i),
		})
	}
	model.refreshFilter()
	model.filtering = false

	if _, _ = model.Update(tea.KeyMsg{Type: tea.KeyPgDown}); model.cursor != model.visibleRows() {
		t.Fatalf("page down cursor = %d, want %d", model.cursor, model.visibleRows())
	}
	if model.offset == 0 {
		t.Fatal("page down should advance the viewport")
	}
	if _, _ = model.Update(tea.KeyMsg{Type: tea.KeyPgUp}); model.cursor != 0 {
		t.Fatalf("page up cursor = %d, want 0", model.cursor)
	}
	if model.offset != 0 {
		t.Fatalf("page up offset = %d, want 0", model.offset)
	}
}

func TestChoiceListModelEnterFinishesSearchBeforeSelecting(t *testing.T) {
	model := &choiceListModel{
		options: []choiceListOption{
			{label: "first", value: "first"},
			{label: "second", value: "second"},
		},
		width:     80,
		height:    24,
		filtering: true,
	}
	model.refreshFilter()

	model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if model.filtering {
		t.Fatal("first Enter should leave search mode")
	}
	if model.confirmed {
		t.Fatal("first Enter should not select an option")
	}

	model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if !model.confirmed || model.choice != "first" {
		t.Fatalf("second Enter should select the highlighted option; confirmed=%v choice=%q", model.confirmed, model.choice)
	}
}

func TestChoiceListModelEmptyFilterResultsAreSafe(t *testing.T) {
	model := &choiceListModel{
		options: []choiceListOption{{label: "gpt-4o", value: "gpt-4o"}},
		width:   40,
		height:  12,
		filter:  "does-not-exist",
	}
	model.refreshFilter()

	if len(model.filtered) != 0 {
		t.Fatalf("expected no matches, got %d", len(model.filtered))
	}
	model.keepCursorVisible()
	if model.cursor != 0 || model.offset != 0 {
		t.Fatalf("empty result cursor/offset = %d/%d, want 0/0", model.cursor, model.offset)
	}
	if view := model.View(); view == "" {
		t.Fatal("empty search should still render a view")
	}
}
