package opsconn

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

type github struct{ transport }

func (g github) Call(ctx context.Context, cred *OpsCredential, tool string, args json.RawMessage, _ string) (json.RawMessage, error) {
	if tool != "list_runners" {
		return nil, ErrUnknownTool
	}
	var input struct {
		Org    string `json:"org"`
		Owner  string `json:"owner"`
		Repo   string `json:"repo"`
		Cursor string `json:"cursor"`
		Kind   string `json:"kind"`
	}
	if err := decodeArgs(args, &input); err != nil {
		return nil, err
	}
	if input.Kind != "" && input.Kind != "runner" {
		return nil, ErrInput
	}
	if input.Org == "" && input.Owner == "" && input.Repo == "" {
		resources, err := g.organizationRunners(ctx, cred, input.Cursor)
		if err != nil {
			return nil, err
		}
		return json.Marshal(resources)
	}
	var route string
	switch {
	case validPathID(input.Org) && input.Owner == "" && input.Repo == "":
		route = "/orgs/" + url.PathEscape(input.Org)
	case input.Org == "" && validPathID(input.Owner) && validPathID(input.Repo):
		route = "/repos/" + url.PathEscape(input.Owner) + "/" + url.PathEscape(input.Repo)
	default:
		return nil, ErrInput
	}
	page, err := nextPage(input.Cursor)
	if err != nil {
		return nil, err
	}
	resources, err := g.runners(ctx, cred, route, page)
	if err != nil {
		return nil, err
	}
	return json.Marshal(resources)
}

func (g github) runners(ctx context.Context, cred *OpsCredential, route string, page int) (wire.OpsResources, error) {
	var result wire.OpsResources
	const perPage = 50
	req, err := tokenRequest(ctx, http.MethodGet, "https://api.github.com"+route+"/actions/runners?per_page=50&page="+strconv.Itoa(page), nil, g.entry.Auth.Header, cred)
	if err != nil {
		return result, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	status, data, err := g.request(req, cred)
	if err != nil {
		return result, err
	}
	if status < 200 || status >= 300 {
		return result, &UpstreamError{Status: status}
	}
	var response struct {
		Total   int `json:"total_count"`
		Runners []struct {
			ID     int64
			Name   string
			OS     string
			Status string
			Busy   bool
			Labels []struct {
				Name string
			}
		}
	}
	if json.Unmarshal(data, &response) != nil {
		return result, errBadReply
	}
	result = wire.OpsResources{Status: "ok", Total: response.Total, Rows: make([]wire.OpsResource, 0, len(response.Runners))}
	for _, runner := range response.Runners {
		details := []string{runner.OS}
		for _, label := range runner.Labels {
			details = append(details, label.Name)
		}
		state := runner.Status
		if state == "online" && runner.Busy {
			state = "busy"
		}
		result.Rows = append(result.Rows, wire.OpsResource{ID: strconv.FormatInt(runner.ID, 10), Kind: "runner", Name: runner.Name,
			State: state, Detail: strings.Join(details, " · "), Actions: []string{}})
	}
	if page*perPage < response.Total {
		result.Next = strconv.Itoa(page + 1)
	}
	return result, nil
}

func (g github) organizationRunners(ctx context.Context, cred *OpsCredential, cursor string) (wire.OpsResources, error) {
	const limit = 50
	result := wire.OpsResources{Status: "ok", Rows: make([]wire.OpsResource, 0, limit)}
	var start, skip int
	page := 1
	if cursor != "" {
		pieces := strings.Split(cursor, ".")
		if len(pieces) != 3 {
			return result, ErrInput
		}
		var err error
		if start, err = strconv.Atoi(pieces[0]); err != nil || start < 0 || start >= 10 {
			return result, ErrInput
		}
		if page, err = nextPage(pieces[1]); err != nil {
			return result, err
		}
		if skip, err = strconv.Atoi(pieces[2]); err != nil || skip < 0 || skip > limit {
			return result, ErrInput
		}
	}
	req, err := tokenRequest(ctx, http.MethodGet, "https://api.github.com/user/orgs?per_page=10&page=1", nil, g.entry.Auth.Header, cred)
	if err != nil {
		return result, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	status, data, err := g.request(req, cred)
	if err != nil {
		return result, err
	}
	if status != http.StatusOK {
		return result, &UpstreamError{Status: status}
	}
	var orgs []struct{ Login string }
	if json.Unmarshal(data, &orgs) != nil {
		return result, errBadReply
	}
	if len(orgs) == 0 {
		result.Status = "empty"
		return result, nil
	}
	cursorOf := func(index, page, skip int) string {
		return strconv.Itoa(index) + "." + strconv.Itoa(page) + "." + strconv.Itoa(skip)
	}
	for i, org := range orgs[:min(len(orgs), 10)] {
		if i < start || !validPathID(org.Login) {
			continue
		}
		rows, err := g.runners(ctx, cred, "/orgs/"+url.PathEscape(org.Login), page)
		if err != nil {
			var failure *UpstreamError
			if errors.As(err, &failure) && failure.Status == http.StatusForbidden {
				result.Status = "permission_denied"
				page, skip = 1, 0
				continue
			}
			return result, err
		}
		result.Total += rows.Total
		remaining := rows.Rows[min(skip, len(rows.Rows)):]
		take := min(limit-len(result.Rows), len(remaining))
		result.Rows = append(result.Rows, remaining[:take]...)
		if take < len(remaining) {
			result.Next = cursorOf(i, page, skip+take)
			break
		}
		if rows.Next != "" {
			result.Next = cursorOf(i, page+1, 0)
			break
		}
		if len(result.Rows) == limit && i+1 < min(len(orgs), 10) {
			result.Next = cursorOf(i+1, 1, 0)
			break
		}
		page, skip = 1, 0
	}
	return result, nil
}
