package rtutils_lib

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client represents a Request Tracker API client.
type Client struct {
	baseURL string
	token   string
	client  *http.Client

	Tickets      *TicketService
	Users        *UserService
	Assets       *AssetService
	Queues       *QueueService
	CustomFields *CustomFieldService
}

// TicketState contains a ticket resource and its concurrency token.
type TicketState struct {
	Data map[string]interface{}
	ETag string
	URL  string
}

// GetTicketState retrieves a ticket resource and its ETag for conditional updates.
func (c *Client) GetTicketState(ctx context.Context, id string) (*TicketState, error) {
	path := "/ticket/" + url.PathEscape(id)
	var data map[string]interface{}
	resp, err := c.requestWithHeaders(ctx, http.MethodGet, path, nil, nil, &data)
	if err != nil {
		return nil, err
	}
	return &TicketState{Data: data, ETag: resp.Header.Get("ETag"), URL: path}, nil
}

// UpdateTicket updates ticket metadata, optionally enforcing an ETag.
func (c *Client) UpdateTicket(ctx context.Context, path string, fields map[string]interface{}, etag string) (interface{}, error) {
	headers := http.Header{}
	if etag != "" {
		headers.Set("If-Match", etag)
	}
	var result interface{}
	_, err := c.requestWithHeaders(ctx, http.MethodPut, path, fields, headers, &result)
	return result, err
}

// PostTicketAction posts JSON to a permission-filtered ticket hyperlink.
func (c *Client) PostTicketAction(ctx context.Context, path string, fields map[string]string) (interface{}, error) {
	var result interface{}
	_, err := c.requestWithHeaders(ctx, http.MethodPost, path, fields, nil, &result)
	return result, err
}

// NewClient creates a new Request Tracker API client.
func NewClient(baseURL, token string) *Client {
	return NewClientWithTimeout(baseURL, token, 30*time.Second)
}

// NewClientWithTimeout creates a client with a caller-controlled upstream deadline.
func NewClientWithTimeout(baseURL, token string, timeout time.Duration) *Client {
	baseURL = strings.TrimRight(baseURL, "/")
	if !strings.HasSuffix(baseURL, "/REST/2.0") {
		baseURL += "/REST/2.0"
	}

	c := &Client{
		baseURL: baseURL,
		token:   token,
		client:  &http.Client{Timeout: timeout},
	}
	c.Tickets = &TicketService{client: c}
	c.Users = &UserService{client: c}
	c.Assets = &AssetService{client: c}
	c.Queues = &QueueService{client: c}
	c.CustomFields = &CustomFieldService{client: c}
	return c
}

// GetBaseURL returns the internal API base URL.
func (c *Client) GetBaseURL() string {
	return c.baseURL
}

// QueueService handles communication with the queue related methods of the RT API.
type QueueService struct {
	client *Client
}

type Queue struct {
	ID          string `json:"id"`
	Name        string `json:"Name"`
	Description string `json:"Description"`
}

// UnmarshalJSON handles inconsistencies in RT's field naming and types
func (q *Queue) UnmarshalJSON(data []byte) error {
	type Alias Queue
	aux := &struct {
		ID          interface{} `json:"id"`
		Name        interface{} `json:"Name"`
		Description interface{} `json:"Description"`
		*Alias
	}{
		Alias: (*Alias)(q),
	}

	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}

	// Handle ID which can be numeric
	q.ID = parseIDField(aux.ID)

	// Try to get Name from various possible sources
	q.Name = parseStringOrObject(aux.Name)
	if q.Name == "" {
		// Try lowercase 'name'
		var raw map[string]interface{}
		json.Unmarshal(data, &raw)
		if n, ok := raw["name"].(string); ok {
			q.Name = n
		}
	}

	// Try to get Description from various sources
	q.Description = parseStringOrObject(aux.Description)
	if q.Description == "" {
		var raw map[string]interface{}
		json.Unmarshal(data, &raw)
		if d, ok := raw["description"].(string); ok {
			q.Description = d
		}
	}

	return nil
}

func (s *QueueService) Search(ctx context.Context, query string) (*SearchResult[Queue], error) {
	path := "/queues"
	if query == "" {
		path = "/queues/all"
	} else {
		if !json.Valid([]byte(query)) {
			return nil, fmt.Errorf("queue query must be JSON search criteria")
		}
		path += "?query=" + url.QueryEscape(query)
	}
	var result SearchResult[Queue]
	firstPage := true
	for path != "" {
		var page SearchResult[Queue]
		if err := s.client.request(ctx, "GET", path, nil, &page); err != nil {
			return nil, err
		}
		page.Finalize()

		needsExpansion := false
		for _, q := range page.Items {
			if q.Name == "" {
				needsExpansion = true
				break
			}
		}
		if needsExpansion && len(page.Items) > 0 {
			if err := s.Expand(ctx, &page); err != nil {
				return nil, err
			}
		}

		if firstPage {
			result = page
			result.Items = nil
			firstPage = false
		}
		result.Items = append(result.Items, page.Items...)
		path = strings.TrimSpace(page.NextPage)
	}
	result.Count = len(result.Items)
	return &result, nil
}

// Expand fetches full details for each queue in the search result.
func (s *QueueService) Expand(ctx context.Context, result *SearchResult[Queue]) error {
	log.Printf("DEBUG: Queues: Expanding %d search results...", len(result.Items))
	var firstErr error
	for i := range result.Items {
		var fullQueue Queue
		err := s.client.request(ctx, "GET", "/queue/"+result.Items[i].ID, nil, &fullQueue)
		if err != nil {
			log.Printf("DEBUG: Queues: Failed to expand queue %s: %v", result.Items[i].ID, err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		result.Items[i] = fullQueue
	}
	return firstErr
}

func (c *Client) request(ctx context.Context, method, path string, body interface{}, out interface{}) error {
	_, err := c.requestWithHeaders(ctx, method, path, body, nil, out)
	return err
}

func (c *Client) requestWithHeaders(ctx context.Context, method, path string, body interface{}, extra http.Header, out interface{}) (*http.Response, error) {
	var reqBody io.Reader
	if body != nil {
		jsonBytes, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal request body: %w", err)
		}
		reqBody = bytes.NewBuffer(jsonBytes)
	}

	requestURL, err := c.resolveURL(path)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, method, requestURL, reqBody)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "token "+c.token)
	for key, values := range extra {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to execute request: %w", err)
	}
	defer resp.Body.Close()

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	if resp.StatusCode >= 400 {
		var apiErr APIError
		apiErr.StatusCode = resp.StatusCode
		apiErr.Message = string(bodyBytes)
		return resp, &apiErr
	}

	if out != nil && len(bodyBytes) > 0 {
		if err := json.Unmarshal(bodyBytes, out); err != nil {
			sample := string(bodyBytes)
			if len(sample) > 500 {
				sample = sample[:500] + "..."
			}
			return resp, fmt.Errorf("failed to decode response: %w. Body: %s", err, sample)
		}
	}

	return resp, nil
}

func (c *Client) resolveURL(path string) (string, error) {
	base, err := url.Parse(c.baseURL)
	if err != nil {
		return "", fmt.Errorf("invalid client base URL: %w", err)
	}

	ref, err := url.Parse(path)
	if err != nil {
		return "", fmt.Errorf("invalid request URL: %w", err)
	}
	if ref.IsAbs() || ref.Host != "" {
		if ref.Scheme != base.Scheme || ref.Host != base.Host || ref.User != nil {
			return "", fmt.Errorf("request URL must use configured RT origin")
		}
		apiPath := strings.TrimRight(base.Path, "/")
		if ref.Path != apiPath && !strings.HasPrefix(ref.Path, apiPath+"/") {
			return "", fmt.Errorf("request URL must remain under configured REST2 path")
		}
		return ref.String(), nil
	}

	return c.baseURL + "/" + strings.TrimLeft(path, "/"), nil
}
