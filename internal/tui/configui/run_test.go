package configui

import "testing"

func TestListViewportHeightForRows(t *testing.T) {
	tests := []struct {
		name string
		rows int
		want int
	}{
		{name: "unknown terminal size uses fallback", rows: 0, want: 16},
		{name: "very short terminal keeps a minimal viewport", rows: 6, want: 2},
		{name: "small terminal reserves screen chrome", rows: 12, want: 4},
		{name: "normal terminal", rows: 24, want: 16},
		{name: "large terminal caps the list", rows: 40, want: 24},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := listViewportHeightForRows(tt.rows); got != tt.want {
				t.Fatalf("listViewportHeightForRows(%d) = %d, want %d", tt.rows, got, tt.want)
			}
		})
	}
}
