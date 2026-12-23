// Package mailchimp keeps the club's Mailchimp audience in step with the
// member records: it adds missing contacts and tags them by membership.
package mailchimp

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// pageSize is the most contacts Mailchimp returns per request.
const pageSize = 1000

// Contact statuses used here. A contact can also be "unsubscribed",
// "cleaned" (its address bounces), "pending" or "transactional".
const (
	statusSubscribed = "subscribed"
	statusArchived   = "archived"
)

// Contact is one address of the audience.
type Contact struct {
	Email  string
	Status string
	Tags   []string // at most 50: Mailchimp lists no more per contact
}

// APIError is an error answer from Mailchimp. It leaves out the "detail"
// text, which can quote the contact's email address: errors are logged.
type APIError struct {
	Status int
	Title  string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("mailchimp answered %d %s", e.Status, e.Title)
}

// aboutContact reports whether the error concerns the one contact of the
// request (a rejected address), not the key, the limits or the service.
func (e *APIError) aboutContact() bool {
	switch e.Status {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusMethodNotAllowed:
		return true
	}
	return false
}

// Client talks to one audience over the Marketing API 3.0.
type Client struct {
	BaseURL    string // e.g. https://us21.api.mailchimp.com/3.0
	APIKey     string // never log it
	AudienceID string
	HTTP       *http.Client
}

// The data center is the end of the key: "...-us21". The pattern is strict
// because it becomes the host the key is sent to.
var keyPattern = regexp.MustCompile(`^[0-9A-Za-z]+-([a-z]{2,4}[0-9]{1,3})$`)

// NewClient returns a client for the audience.
func NewClient(apiKey, audienceID string) (*Client, error) {
	m := keyPattern.FindStringSubmatch(apiKey)
	if m == nil {
		return nil, fmt.Errorf("the Mailchimp API key must end with its data center, like -us21")
	}
	return &Client{BaseURL: "https://" + m[1] + ".api.mailchimp.com/3.0", APIKey: apiKey, AudienceID: audienceID,
		HTTP: &http.Client{Timeout: time.Minute}}, nil
}

func (c *Client) do(ctx context.Context, method, path string, query url.Values, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+"/lists/"+url.PathEscape(c.AudienceID)+path, body)
	if err != nil {
		return err
	}
	req.URL.RawQuery = query.Encode()
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		// Leave out the URL: it has the hash of the contact's address.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return fmt.Errorf("mailchimp request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		var problem struct {
			Title string `json:"title"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&problem) // the body may not be JSON
		return &APIError{Status: resp.StatusCode, Title: problem.Title}
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// contactPath identifies a contact by the MD5 of its lower-cased address.
func contactPath(email string) string {
	sum := md5.Sum([]byte(strings.ToLower(email)))
	return "/members/" + hex.EncodeToString(sum[:])
}

// Contacts returns the contacts with the given status ("" for Mailchimp's
// default listing).
func (c *Client) Contacts(ctx context.Context, status string) ([]Contact, error) {
	var out []Contact
	for {
		q := url.Values{"count": {strconv.Itoa(pageSize)}, "offset": {strconv.Itoa(len(out))},
			"fields": {"members.email_address,members.status,members.tags,total_items"}}
		if status != "" {
			q.Set("status", status)
		}
		var page struct {
			Members []struct {
				Email  string `json:"email_address"`
				Status string `json:"status"`
				Tags   []struct {
					Name string `json:"name"`
				} `json:"tags"`
			} `json:"members"`
			Total int `json:"total_items"`
		}
		if err := c.do(ctx, http.MethodGet, "/members", q, nil, &page); err != nil {
			return nil, err
		}
		for _, m := range page.Members {
			contact := Contact{Email: m.Email, Status: m.Status}
			for _, t := range m.Tags {
				contact.Tags = append(contact.Tags, t.Name)
			}
			out = append(out, contact)
		}
		if len(out) >= page.Total {
			return out, nil
		}
		if len(page.Members) == 0 {
			return nil, fmt.Errorf("mailchimp listed %d of %d contacts", len(out), page.Total)
		}
	}
}

// Add adds a contact as subscribed. If the address turns out to be in the
// audience already, its subscription status stays as it is.
func (c *Client) Add(ctx context.Context, email, firstName, lastName string) error {
	return c.do(ctx, http.MethodPut, contactPath(email), url.Values{"skip_merge_validation": {"true"}}, map[string]any{
		"email_address": email,
		"status_if_new": statusSubscribed,
		"merge_fields":  map[string]string{"FNAME": firstName, "LNAME": lastName},
	}, nil)
}

// SetTags adds and removes tags of a contact. Mailchimp creates tags it does
// not know. Automations that a tag starts do not run.
func (c *Client) SetTags(ctx context.Context, email string, add, remove []string) error {
	type tag struct {
		Name   string `json:"name"`
		Status string `json:"status"`
	}
	var tags []tag
	for _, n := range add {
		tags = append(tags, tag{n, "active"})
	}
	for _, n := range remove {
		tags = append(tags, tag{n, "inactive"})
	}
	return c.do(ctx, http.MethodPost, contactPath(email)+"/tags", nil, map[string]any{"tags": tags, "is_syncing": true}, nil)
}
