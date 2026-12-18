package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"minigw/core"
)

const graphPublishHelp = "minigw project graph publish <project> <file.ndjson> --revision <label> --token-file F (or --token-fd N) --gateway http://host:port --gateway-key <pinned-public-key>"

// This path never loads a profile, routes a member connection or creates a device key.
type machineSender func(string, []byte, string, string, string, any) (int, []byte, error)

func graphPublish(args []string, out io.Writer) error {
	return graphPublishWith(args, out, machineRequest)
}

func graphPublishWith(args []string, out io.Writer, request machineSender) error {
	fs := flag.NewFlagSet("graph publish", flag.ContinueOnError)
	label := fs.String("revision", "", "revision label")
	tokenFile := fs.String("token-file", "", "protected token file")
	tokenFD := fs.Int("token-fd", -1, "inherited token descriptor")
	address := fs.String("gateway", "", "explicit gateway address")
	pin := fs.String("gateway-key", "", "pinned Noise public key")
	pos, e := parseFlags(fs, args)
	if e != nil || len(pos) != 2 || *label == "" || (*tokenFile == "") == (*tokenFD < 0) {
		return errors.New(graphPublishHelp)
	}
	if !regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`).MatchString(pos[0]) {
		return errors.New("invalid project reference")
	}
	u, e := url.Parse(*address)
	if e != nil || u.Scheme != "http" || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("publish requires an explicit http://host:port gateway address (Noise encrypted)")
	}
	key, e := fromBase64url(*pin)
	if e != nil || len(key) != 32 {
		return errors.New("publish requires a pinned gateway public key")
	}
	var token *os.File
	if *tokenFile != "" {
		token, e = os.Open(*tokenFile)
		if e != nil {
			return errors.New("cannot open token file")
		}
	} else {
		token = os.NewFile(uintptr(*tokenFD), "machine-token")
		if token == nil {
			return errors.New("invalid token descriptor")
		}
	}
	defer token.Close()
	if *tokenFile != "" {
		fi, err := token.Stat()
		if err != nil || !fi.Mode().IsRegular() || !privateMachineTokenFile(token) {
			return errors.New("token file must be a private regular file")
		}
	}
	b, e := io.ReadAll(io.LimitReader(token, 256))
	if e != nil {
		return errors.New("cannot read machine token")
	}
	credential := strings.TrimSpace(string(b))
	id, secret, ok := strings.Cut(credential, ".")
	if !ok || len(id) != 32 || len(secret) != 64 {
		return errors.New("invalid machine token file")
	}
	if _, e = hex.DecodeString(id + secret); e != nil {
		return errors.New("invalid machine token file")
	}
	f, e := os.Open(pos[1])
	if e != nil {
		return e
	}
	defer f.Close()
	fi, e := f.Stat()
	if e != nil {
		return e
	}
	if !fi.Mode().IsRegular() || fi.Size() < 1 || fi.Size() > core.GraphMaxInput {
		return errors.New("graph input must be a regular NDJSON file of at most 256 MiB")
	}
	h := sha256.New()
	if _, e = io.Copy(h, f); e != nil {
		return e
	}
	if _, e = f.Seek(0, io.SeekStart); e != nil {
		return e
	}
	send := func(method, path string, body any) (int, []byte, error) {
		return request(strings.TrimRight(*address, "/"), key, credential, method, path, body)
	}
	base := "/minigw/v1/projects/" + pos[0] + "/graph/imports"
	status, b, e := send("POST", base, map[string]any{"revision": *label, "size": fi.Size(), "sha256": hex.EncodeToString(h.Sum(nil))})
	if e != nil {
		return e
	}
	if status != 200 {
		return gatewayError(status, b, nil)
	}
	var upload struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(b, &upload) != nil || len(upload.ID) != 16 {
		return errors.New("invalid graph upload response")
	}
	if _, e = hex.DecodeString(upload.ID); e != nil {
		return errors.New("invalid graph upload response")
	}
	base += "/" + upload.ID
	buf := make([]byte, core.GraphChunkSize)
	for index := 0; ; index++ {
		n, err := io.ReadFull(f, buf)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return err
		}
		if n == 0 {
			break
		}
		status, b, e = send("PUT", base+"/chunks/"+strconv.Itoa(index), map[string]any{"data": buf[:n]})
		if e != nil {
			return e
		}
		if status != 200 {
			return gatewayError(status, b, nil)
		}
	}
	end := time.Now().Add(11 * time.Minute)
	for {
		status, b, e = send("POST", base+"/commit", nil)
		if e != nil {
			return e
		}
		if status == 200 {
			_, e = fmt.Fprintln(out, string(b))
			return e
		}
		if status != 202 {
			return gatewayError(status, b, nil)
		}
		if time.Now().After(end) {
			return errors.New("graph publication deadline exceeded")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func machineRequest(address string, key []byte, credential, method, path string, body any) (int, []byte, error) {
	var b []byte
	var e error
	if body != nil {
		b, e = json.Marshal(body)
		if e != nil {
			return 0, nil, e
		}
	}
	r, e := http.NewRequest(method, address+path, bytes.NewReader(b))
	if e != nil {
		return 0, nil, errors.New("invalid gateway address")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, e := dialAdmin(ctx, r.URL.Host, key)
	if e != nil {
		return 0, nil, errors.New("cannot establish pinned gateway connection")
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(30 * time.Second))
	r.Header.Set("Authorization", "MinigwMachine "+credential)
	r.Header.Set("Content-Type", "application/json")
	r.Close = true
	if e = r.Write(c); e != nil {
		return 0, nil, errors.New("machine publication transport failed")
	}
	response, e := http.ReadResponse(bufio.NewReader(c), r)
	if e != nil {
		return 0, nil, errors.New("machine publication transport failed")
	}
	defer response.Body.Close()
	b, e = io.ReadAll(io.LimitReader(response.Body, 1<<20))
	return response.StatusCode, b, e
}

func machineTokenAdmin(a *adminClient, pos []string, out io.Writer) error {
	if len(pos) < 2 || len(pos) > 3 {
		return errors.New("minigw gw project machine-token <project> issue|list|revoke [id]|reset")
	}
	method := map[string]string{"issue": "POST", "list": "GET", "revoke": "DELETE", "reset": "POST"}[pos[1]]
	if method == "" || (pos[1] == "revoke") != (len(pos) == 3) {
		return errors.New("invalid machine-token operation")
	}
	path := "/projects/" + strconv.FormatInt(projectID(a, pos[0]), 10) + "/machine-token"
	if pos[1] == "reset" {
		path += "/reset"
	}
	if len(pos) == 3 {
		path += "/" + url.PathEscape(pos[2])
	}
	status, b, e := a.request(method, path, nil)
	if e != nil {
		return e
	}
	if status != 200 {
		return gatewayError(status, b, nil)
	}
	if pos[1] == "issue" {
		var result struct {
			Credential string `json:"credential"`
		}
		if json.Unmarshal(b, &result) != nil || result.Credential == "" {
			return errors.New("invalid token issuance response")
		}
		_, e = fmt.Fprintln(out, result.Credential)
	} else {
		_, e = fmt.Fprintln(out, string(b))
	}
	return e
}
