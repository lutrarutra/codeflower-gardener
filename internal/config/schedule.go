package config

import (
	"fmt"
	"hash/fnv"
	"strconv"
	"strings"
	"time"
)

// Schedule is a parsed five-field cron expression (minute hour day-of-month
// month day-of-week, UTC) or an alias placed in a slot of its own.
type Schedule struct {
	// Alias is daily, weekly or monthly, else empty.
	Alias string
	// Expression is the cron expression (empty for an alias).
	Expression string
	fields     [5]map[int]bool
	// Restricted day fields: cron runs on either matching when both are set.
	domStar, dowStar bool
}

var fieldRanges = [5][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 6}}

// ParseSchedule reads a schedule: daily, weekly, monthly or a cron expression.
func ParseSchedule(text string) (*Schedule, error) {
	text = strings.TrimSpace(text)
	switch text {
	case "":
		return nil, fmt.Errorf("required: daily, weekly, monthly or a cron expression")
	case "daily", "weekly", "monthly":
		return &Schedule{Alias: text}, nil
	}
	parts := strings.Fields(text)
	if len(parts) != 5 {
		return nil, fmt.Errorf("%q: a cron expression has five fields (minute hour day month weekday)", text)
	}
	schedule := &Schedule{Expression: text, domStar: parts[2] == "*", dowStar: parts[4] == "*"}
	for index, part := range parts {
		values, err := parseField(part, fieldRanges[index][0], fieldRanges[index][1], index == 4)
		if err != nil {
			return nil, fmt.Errorf("%q: field %d: %v", text, index+1, err)
		}
		schedule.fields[index] = values
	}
	return schedule, nil
}

func parseField(text string, low, high int, weekday bool) (map[int]bool, error) {
	values := map[int]bool{}
	for _, item := range strings.Split(text, ",") {
		step := 1
		if base, stepText, found := strings.Cut(item, "/"); found {
			parsed, err := strconv.Atoi(stepText)
			if err != nil || parsed < 1 {
				return nil, fmt.Errorf("bad step %q", stepText)
			}
			step, item = parsed, base
		}
		from, to := low, high
		if item != "*" {
			start, end, isRange := strings.Cut(item, "-")
			first, err := strconv.Atoi(start)
			if err != nil {
				return nil, fmt.Errorf("bad value %q", item)
			}
			from, to = first, first
			if isRange {
				if to, err = strconv.Atoi(end); err != nil {
					return nil, fmt.Errorf("bad value %q", item)
				}
			} else if step > 1 {
				to = high
			}
		}
		if weekday && to == 7 {
			values[0] = true // 7 is Sunday too
			if from == 7 {
				continue
			}
			to = 6
		}
		if from < low || to > high || from > to {
			return nil, fmt.Errorf("%q is outside %d-%d", item, low, high)
		}
		for value := from; value <= to; value += step {
			values[value] = true
		}
	}
	return values, nil
}

// Slot turns an alias into the cron expression it runs on for one task of one
// repository: a fixed hour (and weekday or day of month) taken from a hash of
// both, so that not every repository runs at the same time.
func (s *Schedule) Slot(repository, task string) *Schedule {
	if s.Alias == "" {
		return s
	}
	hash := fnv.New32a()
	hash.Write([]byte(repository + "/" + task))
	sum := hash.Sum32()
	hour := int(sum % 24)
	var expression string
	switch s.Alias {
	case "daily":
		expression = fmt.Sprintf("0 %d * * *", hour)
	case "weekly":
		expression = fmt.Sprintf("0 %d * * %d", hour, int(sum/24%7))
	default: // monthly, on days every month has
		expression = fmt.Sprintf("0 %d %d * *", hour, 1+int(sum/24%28))
	}
	slot, _ := ParseSchedule(expression)
	return slot
}

// matches reports whether the schedule fires at a minute.
func (s *Schedule) matches(t time.Time) bool {
	f := s.fields
	if !f[0][t.Minute()] || !f[1][t.Hour()] || !f[3][int(t.Month())] {
		return false
	}
	dom, dow := f[2][t.Day()], f[4][int(t.Weekday())]
	switch {
	case s.domStar && s.dowStar:
		return true
	case s.domStar:
		return dow
	case s.dowStar:
		return dom
	default:
		return dom || dow
	}
}

// DueInHour reports whether the schedule fires in the clock hour (UTC) that
// contains now. The gardener's workflow runs once an hour, so a schedule
// counts in whole hours: a task runs at most once per hour.
func (s *Schedule) DueInHour(now time.Time) bool {
	start := now.UTC().Truncate(time.Hour)
	for minute := range 60 {
		if s.matches(start.Add(time.Duration(minute) * time.Minute)) {
			return true
		}
	}
	return false
}

// String is the cron expression, or the alias.
func (s *Schedule) String() string {
	if s.Alias != "" {
		return s.Alias
	}
	return s.Expression
}
