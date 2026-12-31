package analytics

import (
	"bufio"
	"fmt"
	"io"
)

// readEvents scans an access log. Uncountable lines increment the line
// count and produce no event. A token larger than 1 MiB is an error so a
// truncated or binary stream cannot be imported as success.
func readEvents(r io.Reader) ([]Event, int, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	var (
		events []Event
		lines  int
	)
	for sc.Scan() {
		lines++
		ev, ok := EventFromLine(sc.Text())
		if !ok {
			continue
		}
		events = append(events, ev)
	}
	if err := sc.Err(); err != nil {
		return nil, lines, fmt.Errorf("analytics: read log: %w", err)
	}
	return events, lines, nil
}
