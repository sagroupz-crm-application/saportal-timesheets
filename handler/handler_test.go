package handler

import (
	"testing"
	"time"
)

func TestCalculateWorkedHours(t *testing.T) {
	start := time.Date(2026, 12, 1, 9, 0, 0, 0, time.FixedZone("IST", 5*60*60+30*60))
	tests := []struct {
		name         string
		end          time.Time
		breakMinutes int
		wantHours    float64
		wantMinutes  int
		wantError    bool
	}{
		{"standard day with lunch", start.Add(8 * time.Hour), 30, 7.5, 450, false},
		{"short meeting", start.Add(45 * time.Minute), 0, 0.75, 45, false},
		{"overnight shift", start.Add(12 * time.Hour), 60, 11, 660, false},
		{"rounding to hundredths", start.Add(70 * time.Minute), 0, 1.17, 70, false},
		{"break exceeds elapsed", start.Add(30 * time.Minute), 30, 0, 0, true},
		{"end before start", start.Add(-time.Minute), 0, 0, 0, true},
		{"over daily maximum", start.Add(25 * time.Hour), 0, 0, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hours, minutes, err := calculateWorkedHours(start, tt.end, tt.breakMinutes)
			if (err != nil) != tt.wantError {
				t.Fatalf("error=%v wantError=%v", err, tt.wantError)
			}
			if hours != tt.wantHours || minutes != tt.wantMinutes {
				t.Fatalf("got %.2f hours/%d minutes, want %.2f/%d", hours, minutes, tt.wantHours, tt.wantMinutes)
			}
		})
	}
}
