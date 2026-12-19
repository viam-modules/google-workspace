package gmailsyncer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"google.golang.org/api/calendar/v3"
	"google.golang.org/api/option"
)

// calendarScope is read-only access to the account's calendars and events.
const calendarScope = calendar.CalendarReadonlyScope

// calendarEvents lists events in a time range, flattened for a model to read: local times,
// rooms, and whether the user declined.
func (c *component) calendarEvents(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
	if !c.calendar {
		return nil, errors.New("calendar access is off for this syncer; set \"calendar\": true and sign in again")
	}
	c.mu.Lock()
	hc := c.http
	c.mu.Unlock()
	if hc == nil {
		return nil, errors.New("not signed in to Google yet")
	}
	now := time.Now()
	start, end := now, now.Add(24*time.Hour)
	if s, _ := cmd["start"].(string); s != "" {
		t, err := parseWhen(s)
		if err != nil {
			return nil, fmt.Errorf("start: %w", err)
		}
		start = t
	}
	if s, _ := cmd["end"].(string); s != "" {
		t, err := parseWhen(s)
		if err != nil {
			return nil, fmt.Errorf("end: %w", err)
		}
		end = t
	}
	if !end.After(start) {
		return nil, errors.New("end must be after start")
	}
	calID, _ := cmd["calendar"].(string)
	if calID == "" {
		calID = "primary"
	}
	limit := int64(50)
	if v, ok := cmd["limit"].(float64); ok && v > 0 {
		limit = min(int64(v), 250)
	}
	svc, err := calendar.NewService(ctx, option.WithHTTPClient(hc))
	if err != nil {
		return nil, err
	}
	call := svc.Events.List(calID).Context(ctx).SingleEvents(true).OrderBy("startTime").
		TimeMin(start.Format(time.RFC3339)).TimeMax(end.Format(time.RFC3339)).MaxResults(limit)
	if q, _ := cmd["query"].(string); q != "" {
		call = call.Q(q)
	}
	res, err := call.Do()
	if err != nil {
		if strings.Contains(err.Error(), "insufficient") || strings.Contains(err.Error(), "403") {
			return nil, fmt.Errorf("google refused calendar access (sign in again after turning calendar on, and enable the Google Calendar API in the Google project): %w", err)
		}
		return nil, err
	}
	loc := time.Local
	events := make([]interface{}, 0, len(res.Items))
	for _, e := range res.Items {
		if e.Status == "cancelled" {
			continue
		}
		ev := map[string]interface{}{"summary": e.Summary}
		if e.Start != nil && e.Start.DateTime == "" {
			ev["all_day"] = true
			ev["start"], ev["end"] = e.Start.Date, e.End.Date
		} else {
			ev["start"], ev["end"] = localTime(e.Start, loc), localTime(e.End, loc)
		}
		if e.Location != "" {
			ev["location"] = e.Location
		}
		var rooms []interface{}
		for _, a := range e.Attendees {
			if a.Resource {
				rooms = append(rooms, a.DisplayName)
			}
			if a.Self && a.ResponseStatus != "" {
				ev["my_response"] = a.ResponseStatus // accepted, declined, tentative, needsAction
			}
		}
		if len(rooms) > 0 {
			ev["rooms"] = rooms
		}
		if e.EventType != "" && e.EventType != "default" {
			ev["type"] = e.EventType // focusTime, outOfOffice, workingLocation, ...
		}
		if e.Transparency == "transparent" {
			ev["shows_as"] = "free"
		}
		events = append(events, ev)
	}
	return map[string]interface{}{
		"now":      now.In(loc).Format("2006-01-02 15:04 MST (Monday)"),
		"calendar": calID,
		"from":     start.In(loc).Format(time.RFC3339),
		"to":       end.In(loc).Format(time.RFC3339),
		"events":   events,
	}, nil
}

func localTime(t *calendar.EventDateTime, loc *time.Location) string {
	if t == nil {
		return ""
	}
	p, err := time.Parse(time.RFC3339, t.DateTime)
	if err != nil {
		return t.DateTime
	}
	return p.In(loc).Format("2006-01-02 15:04")
}

// parseWhen takes RFC 3339, or a local "2006-01-02 15:04" / "2006-01-02".
func parseWhen(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	for _, f := range []string{time.RFC3339, "2006-01-02T15:04", "2006-01-02 15:04", "2006-01-02"} {
		var t time.Time
		var err error
		if f == time.RFC3339 {
			t, err = time.Parse(f, s)
		} else {
			t, err = time.ParseInLocation(f, s, time.Local)
		}
		if err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("want a time like 2026-12-18T09:00:00-05:00 or 2026-12-18 09:00, got %q", s)
}

// calendarPrompt is added to a chat agent's system prompt when this syncer
// is one of its tool_components.
const calendarPrompt = `Calendar: calendar_events reads the user's Google Calendar. Check it before answering questions about their schedule, and use the current time it reports rather than guessing.`

// calendarTool is calendar_events in the chat agent's tool_components
// format (plain JSON types, so it survives protobuf Struct).
func calendarTool() map[string]interface{} {
	str := func(d string) map[string]interface{} {
		return map[string]interface{}{"type": "string", "description": d}
	}
	return map[string]interface{}{
		"name": "calendar_events",
		"description": "List the user's Google Calendar events in a time range (default: the next 24 hours), in the machine's local time, " +
			"with location, meeting rooms, and the user's response (declined events don't need them). The result also gives the current time.",
		"parameters": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"start":    str("start of the range, e.g. 2026-12-18 09:00 or RFC 3339 (default: now)"),
				"end":      str("end of the range (default: 24 hours after start)"),
				"query":    str("only events matching this text (title, description, location, attendees)"),
				"calendar": str("calendar id (default: primary)"),
			},
		},
		"read_only": true,
	}
}

// toolsCommand answers a chat agent's {"command": "tools"}: calendar_events
// when calendar is on, nothing otherwise.
func (c *component) toolsCommand() map[string]interface{} {
	if !c.calendar {
		return map[string]interface{}{"tools": []interface{}{}, "prompt": ""}
	}
	return map[string]interface{}{"tools": []interface{}{calendarTool()}, "prompt": calendarPrompt}
}

// callTool answers {"command": "call_tool", "name": "calendar_events", "arguments": {...}}.
func (c *component) callTool(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
	if name, _ := cmd["name"].(string); name != "calendar_events" {
		return nil, fmt.Errorf("unknown tool %q (have calendar_events)", name)
	}
	args := map[string]interface{}{}
	switch a := cmd["arguments"].(type) {
	case map[string]interface{}:
		args = a
	case string:
		if strings.TrimSpace(a) != "" {
			if err := json.Unmarshal([]byte(a), &args); err != nil {
				return nil, fmt.Errorf("arguments: %w", err)
			}
		}
	}
	req := map[string]interface{}{"command": "calendar_events"}
	for _, k := range []string{"start", "end", "query", "calendar"} {
		if v, ok := args[k].(string); ok && v != "" {
			req[k] = v
		}
	}
	out, err := c.calendarEvents(ctx, req)
	if err != nil {
		return nil, err
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return nil, err
	}
	return map[string]interface{}{"result": string(b)}, nil
}
