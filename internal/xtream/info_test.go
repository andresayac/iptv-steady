package xtream

import (
	"testing"
	"time"
)

func TestRunningTimeIsReadAsPanelsWriteIt(t *testing.T) {
	cases := map[string]struct {
		info Info
		want time.Duration
	}{
		"seconds as a number": {Info{"duration_secs": float64(5400)}, 90 * time.Minute},
		"seconds as text":     {Info{"duration_secs": "2700"}, 45 * time.Minute},
		"clock":               {Info{"duration": "01:52:10"}, time.Hour + 52*time.Minute + 10*time.Second},
		"seconds win":         {Info{"duration_secs": "60", "duration": "02:00:00"}, time.Minute},
		"zero seconds":        {Info{"duration_secs": "0", "duration": "00:42:00"}, 42 * time.Minute},
		"nothing":             {Info{}, 0},
		"no info":             {nil, 0},
		"not a clock":         {Info{"duration": "112 min"}, 0},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if got := c.info.RunningTime(); got != c.want {
				t.Fatalf("running time = %s; want %s", got, c.want)
			}
		})
	}
}

func TestPictureComesFromTheVideoTrack(t *testing.T) {
	width, height := Info{"video": map[string]any{"width": float64(1920), "height": "1080"}}.Picture()
	if width != 1920 || height != 1080 {
		t.Fatalf("picture = %dx%d", width, height)
	}
	if width, height := (Info{"video": []any{}}).Picture(); width != 0 || height != 0 {
		t.Fatalf("picture without a video track = %dx%d", width, height)
	}
}
