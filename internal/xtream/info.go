package xtream

import (
	"strconv"
	"strings"
	"time"
)

// Info is the "info" object of get_vod_info or of an episode, as panels write it: numbers may come as text.
type Info map[string]any

// RunningTime reads duration_secs, or duration as HH:MM:SS. It is zero when the panel gives neither.
func (i Info) RunningTime() time.Duration {
	if seconds := whole(i["duration_secs"]); seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	text, _ := i["duration"].(string)
	parts := strings.Split(text, ":")
	if len(parts) != 3 {
		return 0
	}
	var total time.Duration
	for at, unit := range []time.Duration{time.Hour, time.Minute, time.Second} {
		value, err := strconv.Atoi(strings.TrimSpace(parts[at]))
		if err != nil || value < 0 {
			return 0
		}
		total += time.Duration(value) * unit
	}
	return total
}

// Picture is the video's width and height, when the panel probed the file.
func (i Info) Picture() (width, height int) {
	video, _ := i["video"].(map[string]any)
	return int(whole(video["width"])), int(whole(video["height"]))
}

func whole(value any) int64 {
	switch typed := value.(type) {
	case float64:
		return int64(typed)
	case string:
		parsed, _ := strconv.ParseInt(strings.TrimSpace(typed), 10, 64)
		return parsed
	}
	return 0
}
