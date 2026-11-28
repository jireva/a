package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const maxRequestBytes = 400000

type toolFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type toolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function toolFunction `json:"function"`
	Rejected bool         `json:"-"`
}

type message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	Reasoning  string     `json:"reasoning_content,omitempty"`
	ToolCalls  []toolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Transient  bool       `json:"-"`
	Summary    bool       `json:"-"`
	Compaction bool       `json:"-"`
}

type conversation struct {
	name           string
	path           string
	loaded         bool
	messages       []message
	server         string
	model          string
	effort         string
	noTools        bool
	ultra          bool
	subagent       bool
	mounts         []sandboxMount
	hostInput      *bufio.Reader
	transcript     *os.Root
	transcriptName string
	fork           bool
	compacted      bool
	toolLogLine    int
	assistantLine  int
	status         io.Writer
	nextTranscript func() (string, error)
	commands       shellCommands
}

func (c *conversation) turn(prompt string, out, reasoningOut io.Writer) (string, error) {
	defer c.commands.endTurn()
	if !utf8.ValidString(prompt) {
		return "", errors.New("prompt is not valid UTF-8")
	}
	if err := c.load(); err != nil {
		return "", err
	}
	history := append([]message(nil), c.messages...)
	boundary := len(history)
	history = append(history, message{Role: "user", Content: prompt})
	definitions := availableTools
	if c.hostInput == nil || c.subagent {
		definitions = definitions[:len(definitions)-1]
	}
	if c.noTools {
		definitions = nil
	}
	var emitted strings.Builder
	forceCompaction := c.compacted
	for {
		request := c.requestMessages(history)
		body, err := encodeRequest(c.model, c.effort, request, definitions)
		if err != nil {
			return "", err
		}
		if forceCompaction || len(body) > maxRequestBytes {
			history, err = c.compact(history, boundary, definitions)
			if err != nil {
				return "", fmt.Errorf("compact transcript: %w", err)
			}
			request = c.requestMessages(history)
			forceCompaction = false
		} else if c.fork {
			// Initial compaction can fork directly from the source. Otherwise,
			// switch before the turn can write to the tool log.
			path, root, err := c.openNextTranscript()
			if err != nil {
				return "", err
			}
			if err := c.switchTranscript(path, root); err != nil {
				return "", err
			}
		}

		completion, err := streamCompletion(c.server, c.model, c.effort, request, definitions, out, reasoningOut, c.status)
		if err != nil {
			return "", err
		}
		response := completion.Message
		emitted.WriteString(response.Content)
		if len(response.ToolCalls) == 0 {
			c.commands.endTurn()
			history = append(history, response)
			for i := range history {
				history[i].Reasoning = ""
			}
			line, err := replaceTranscript(c.transcript, c.transcriptName, c.path, history)
			if err != nil {
				return "", err
			}
			c.messages = history
			c.assistantLine = line
			return emitted.String(), nil
		}

		if response.Content != "" {
			if err := responseGap(reasoningOut, response.Content); err != nil {
				return "", fmt.Errorf("write assistant gap: %w", err)
			}
		}
		calls, results, err := c.runTools(response.ToolCalls, completion.FinishReason, reasoningOut)
		if err != nil {
			return "", err
		}
		response.ToolCalls = calls
		boundary = len(history)
		history = append(history, response)
		history = append(history, results...)
	}
}

func responseGap(w io.Writer, response string) error {
	newlines := 0
	for i := len(response); i > 0 && response[i-1] == '\n' && newlines < 2; {
		newlines++
		i--
		if i > 0 && response[i-1] == '\r' {
			i--
		}
	}
	_, err := io.WriteString(w, strings.Repeat("\n", 2-newlines))
	return err
}

func (c *conversation) compact(history []message, boundary int, definitions []toolDefinition) ([]message, error) {
	if boundary == 0 {
		return nil, errors.New("transcript has no history to compact")
	}
	status := c.status
	if status == nil {
		status = io.Discard
	}
	if _, err := fmt.Fprintf(status, "… Compacting transcript\n  %s\n\n", c.path); err != nil {
		return nil, fmt.Errorf("write compaction status: %w", err)
	}

	request := append([]message(nil), history[:boundary]...)
	request = append(request, message{Role: "user", Content: compactionPrompt})
	result, err := streamCompletion(c.server, c.model, c.effort, request, nil, io.Discard, io.Discard, status)
	if err != nil {
		return nil, err
	}
	if result.FinishReason != "stop" {
		return nil, fmt.Errorf("checkpoint ended with finish reason %q", result.FinishReason)
	}
	if len(result.Message.ToolCalls) != 0 {
		return nil, errors.New("checkpoint contains tool calls")
	}
	if strings.TrimSpace(result.Message.Content) == "" {
		return nil, errors.New("checkpoint is empty")
	}

	summary := message{
		Role:    "user",
		Content: summaryBlock(c.path, result.Message.Content),
		Summary: true,
	}
	next := make([]message, 1, 1+len(history)-boundary)
	next[0] = summary
	next = append(next, history[boundary:]...)
	body, err := encodeRequest(c.model, c.effort, c.requestMessages(next), definitions)
	if err != nil {
		return nil, err
	}
	if len(body) > maxRequestBytes {
		return nil, errors.New("checkpoint does not reduce the request below the context limit")
	}

	path, root, err := c.openNextTranscript()
	if err != nil {
		return nil, err
	}
	newName := filepath.Base(path)
	if _, err := replaceTranscript(root, newName, path, []message{summary}); err != nil {
		root.Close()
		return nil, err
	}

	if !c.compacted && !c.fork {
		old := history[:boundary]
		if history[boundary].Role != "user" {
			old = history
		}
		closed := append([]message(nil), old...)
		closed = append(closed, message{Compaction: true})
		if _, err := replaceTranscript(c.transcript, c.transcriptName, c.path, closed); err != nil {
			root.Remove(newName)
			root.Close()
			return nil, err
		}
	}

	closeErr := c.switchTranscript(path, root)
	c.messages = []message{summary}
	if _, err := fmt.Fprintf(status, "… Continuing in transcript\n  %s\n\n", path); err != nil {
		return nil, fmt.Errorf("write compaction status: %w", err)
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return next, nil
}

func summaryBlock(path, checkpoint string) string {
	return "You are continuing a session whose earlier conversation was compacted into the checkpoint below.\n\n" +
		"The full transcript before compaction is:\n" + path +
		"\n\nRead that transcript if more detail is needed.\n\nCheckpoint:\n" + checkpoint
}

func (c *conversation) load() error {
	if c.loaded {
		return nil
	}
	path, err := resolveTranscriptPath(c.name)
	if err != nil {
		return err
	}
	root, err := openTranscriptRoot(path)
	if err != nil {
		return err
	}
	c.path = path
	name := filepath.Base(path)

	if c.fork {
		// Only a writable transcript owns its tool log.
		defer root.Close()
	} else {
		c.transcript, c.transcriptName = root, name
	}
	data, err := root.ReadFile(name)
	if err != nil {
		if !c.fork && errors.Is(err, os.ErrNotExist) {
			c.loaded = true
			return nil
		}
		return fmt.Errorf("read transcript %q: %w", path, err)
	}
	c.messages, err = parseTranscript(data)
	if err != nil {
		return fmt.Errorf("parse transcript %q: %w", path, err)
	}
	if len(c.messages) != 0 && c.messages[len(c.messages)-1].Compaction {
		c.compacted = true
		c.messages = c.messages[:len(c.messages)-1]
	}
	c.loaded = true
	return nil
}
