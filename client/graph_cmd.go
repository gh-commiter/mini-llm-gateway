package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"time"

	"minigw/core"
)

const graphHelp = `minigw gw graph import <project> <file.ndjson> [--revision <label>]
minigw gw graph list <project>
minigw project graph search <project> <text> [--revision <server-id>]
minigw project graph entity <project> <key> [--revision <server-id>]
minigw project graph impact <project> <key> [--depth <1-6>] [--revision <server-id>]
minigw project graph trace <project> <key> [--depth <1-6>] [--revision <server-id>]`

func graphAdminCommand(args []string) {
	fs := flag.NewFlagSet("graph", flag.ContinueOnError)
	label := fs.String("revision", "", "revision label")
	cfg := fs.String("config", defaultServeConfigPath(), "config file")
	pos, e := parseFlags(fs, args)
	if e != nil || len(pos) < 2 {
		fail(graphHelp)
	}
	a := openAdmin(*cfg)
	if e = graphAdmin(a, pos, *label, os.Stdout); e != nil {
		fail(e.Error())
	}
}
func graphAdmin(a *adminClient, pos []string, label string, out io.Writer) error {
	if len(pos) < 2 {
		return errors.New(graphHelp)
	}
	if pos[0] != "list" && pos[0] != "import" {
		return errors.New(graphHelp)
	}
	if pos[0] == "list" && len(pos) != 2 || pos[0] == "import" && len(pos) != 3 {
		return errors.New(graphHelp)
	}
	send := func(method, path string, body, out any) error {
		status, b, e := a.request(method, path, body)
		if e != nil {
			return e
		}
		if status < 200 || status >= 300 {
			return gatewayError(status, b, nil)
		}
		if out != nil {
			return json.Unmarshal(b, out)
		}
		return nil
	}
	if pos[0] == "list" {
		path := "/projects/" + strconv.FormatInt(projectID(a, pos[1]), 10) + "/graph"
		var result json.RawMessage
		if e := send("GET", path, nil, &result); e != nil {
			return e
		}
		_, e := fmt.Fprintln(out, string(result))
		return e
	}
	f, fi, label, e := openGraphInput(pos[2], label)
	if e != nil {
		return e
	}
	defer f.Close()
	path := "/projects/" + strconv.FormatInt(projectID(a, pos[1]), 10) + "/graph"
	var upload struct {
		ID string `json:"id"`
	}
	if e = send("POST", path+"/imports", map[string]any{"revision": label, "size": fi.Size()}, &upload); e != nil {
		return e
	}
	path += "/imports/" + upload.ID
	completed := false
	defer func() {
		if !completed {
			a.request("DELETE", path, nil)
		}
	}()
	buf := make([]byte, core.GraphChunkSize)
	for index := 0; ; index++ {
		n, readErr := io.ReadFull(f, buf)
		if readErr != nil && readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
			return readErr
		}
		if n == 0 {
			break
		}
		if e = send("PUT", path+"/chunks/"+strconv.Itoa(index), map[string]any{"data": buf[:n]}, nil); e != nil {
			return e
		}
		if readErr == io.ErrUnexpectedEOF {
			break
		}
	}
	status, body, e := a.request("POST", path+"/commit", nil)
	if e != nil {
		return e
	}
	end := time.Now().Add(11 * time.Minute)
	for status == 202 {
		if time.Now().After(end) {
			return errors.New("graph import deadline exceeded")
		}
		time.Sleep(100 * time.Millisecond)
		status, body, e = a.request("GET", path, nil)
		if e != nil {
			return e
		}
	}
	if status != 200 {
		return gatewayError(status, body, nil)
	}
	result := json.RawMessage(body)
	completed = true
	_, e = fmt.Fprintln(out, string(result))
	return e
}

func openGraphInput(path, label string) (*os.File, os.FileInfo, string, error) {
	invalid := errors.New("graph input must be a regular NDJSON file of at most 256 MiB (no stdin or pipes)")
	fi, e := os.Stat(path)
	if e != nil {
		return nil, nil, "", fmt.Errorf("%w: %v", invalid, e)
	}
	if !fi.Mode().IsRegular() {
		return nil, nil, "", invalid
	}
	f, e := os.Open(path)
	if e != nil {
		return nil, nil, "", e
	}
	fi, e = f.Stat()
	if e == nil && (!fi.Mode().IsRegular() || fi.Size() < 1 || fi.Size() > core.GraphMaxInput) {
		e = invalid
	}
	if e == nil {
		label, e = core.GraphImportLabel(f, label)
	}
	if e == nil {
		_, e = f.Seek(0, io.SeekStart)
	}
	if e != nil {
		f.Close()
		return nil, nil, "", e
	}
	return f, fi, label, nil
}
func (e *projectEnv) projectGraph(args []string) error {
	if len(args) > 0 && args[0] == "publish" {
		return graphPublish(args[1:], e.out)
	}
	fs := flag.NewFlagSet("project graph", flag.ContinueOnError)
	revision := fs.String("revision", "", "retained server revision id")
	depth := fs.Int("depth", 3, "traversal depth (1-6)")
	pos, err := parseFlags(fs, args)
	if err != nil || len(pos) != 3 || (pos[0] != "search" && pos[0] != "entity" && pos[0] != "impact" && pos[0] != "trace") {
		return errors.New(graphHelp)
	}
	traversal := pos[0] == "impact" || pos[0] == "trace"
	depthSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "depth" {
			depthSet = true
		}
	})
	if *depth < 1 || *depth > 6 || (depthSet && !traversal) {
		return errors.New(graphHelp)
	}
	c, _ := e.connect()
	id, err := e.projectIDOf(c, pos[1])
	if err != nil {
		return err
	}
	field := "text"
	if pos[0] == "entity" || traversal {
		field = "key"
	}
	q := url.Values{field: {pos[2]}}
	if traversal {
		q.Set("depth", strconv.Itoa(*depth))
	}
	if *revision != "" {
		q.Set("revision", *revision)
	}
	path := fmt.Sprintf("%s/%d/graph/%s?%s", apiProjects, id, pos[0], q.Encode())
	st, b, h := e.do(c, "GET", path, nil, nil)
	if st != 200 {
		return gatewayError(st, b, h)
	}
	_, err = fmt.Fprintln(e.out, string(b))
	return err
}
