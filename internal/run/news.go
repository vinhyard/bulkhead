package run

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// News is what Bulkhead did for a run, in one or more lines, or what Claude Code said
// or ran, in lines with broker.Mark. It is safe to show in a terminal.
type News struct {
	Time time.Time `json:"time"`
	Text string    `json:"text"`
}

// maxNews is how large a run's news may get on the Mac. A guest can print lines
// without end.
const maxNews = 4 << 20

func newsFile(state, id string) string { return filepath.Join(state, "news", id+".jsonl") }

// ReadNews returns the news of a run so far. A run without any has none.
func ReadNews(state, id string) ([]News, error) {
	file, err := os.Open(newsFile(state, id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	defer file.Close()
	var all []News
	for lines := bufio.NewReader(file); ; {
		line, err := lines.ReadBytes('\n')
		if err == io.EOF {
			// What follows the last whole line is still being written, or a crash
			// cut it off.
			return all, nil
		}
		if err != nil {
			return nil, err
		}
		var n News
		if json.Unmarshal(line, &n) == nil {
			all = append(all, n)
		}
	}
}

// keepNews has the job's news go to say and into the run's file, until close is
// called. A file that cannot be written ends no run.
func (j *job) keepNews(say func(string)) (close func()) {
	path := newsFile(j.State, j.record.ID)
	err := os.MkdirAll(filepath.Dir(path), 0o700)
	var file *os.File
	if err == nil {
		file, err = os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o600)
	}
	var size int64
	if err == nil {
		size, err = file.Seek(0, io.SeekEnd)
	}
	if err == nil && size > 0 {
		// A crash may have left half a line, and the next one must not join it.
		last := make([]byte, 1)
		if _, err = file.ReadAt(last, size-1); err == nil && last[0] != '\n' {
			_, err = file.WriteString("\n")
		}
	}
	if err != nil {
		say(fmt.Sprintf("the news of this run is not kept: %v", err))
		size = maxNews
	}
	var mu sync.Mutex
	closed := false
	j.say = func(text string) {
		mu.Lock()
		defer mu.Unlock()
		if closed { // the owner decided something as the run ended
			return
		}
		say(text)
		if size >= maxNews {
			return
		}
		line, _ := json.Marshal(News{time.Now(), text})
		if size += int64(len(line)) + 1; size >= maxNews {
			line, _ = json.Marshal(News{time.Now(), "there is more, but no room to keep it"})
		}
		if _, err := file.Write(append(line, '\n')); err != nil {
			size = maxNews
		}
	}
	return func() {
		mu.Lock()
		defer mu.Unlock()
		closed = true
		if file != nil {
			file.Close()
		}
	}
}
