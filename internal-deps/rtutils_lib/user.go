package rtutils_lib

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
)

// UserService handles communication with the user related methods of the
// Request Tracker API.
type UserService struct {
	client *Client
}

// Create creates a new user.
func (s *UserService) Create(ctx context.Context, user *User) (string, error) {
	var result ActionResult
	err := s.client.request(ctx, "POST", "/user", user, &result)
	if err != nil {
		return "", err
	}
	return result.ID, nil
}

// Get fetches a user by ID or Name.
func (s *UserService) Get(ctx context.Context, id string) (*User, error) {
	path := "/user/" + url.PathEscape(id)
	var user User
	err := s.client.request(ctx, "GET", path, nil, &user)
	if err != nil {
		return nil, err
	}
	return &user, nil

}

// Search searches for users.
func (s *UserService) Search(ctx context.Context, query string) (*SearchResult[User], error) {
	if !json.Valid([]byte(query)) {
		return nil, fmt.Errorf("user query must be JSON search criteria")
	}
	path := fmt.Sprintf("/users?query=%s", url.QueryEscape(query))
	var result SearchResult[User]
	firstPage := true
	for path != "" {
		var page SearchResult[User]
		if err := s.client.request(ctx, "GET", path, nil, &page); err != nil {
			return nil, err
		}
		page.Finalize()
		if firstPage {
			result = page
			result.Items = nil
			firstPage = false
		}
		result.Items = append(result.Items, page.Items...)
		path = page.NextPage
	}
	result.Count = len(result.Items)
	return &result, nil
}

// SearchByUsernameExact searches for users by exact username.
func (s *UserService) SearchByUsernameExact(ctx context.Context, username string) (*SearchResult[User], error) {
	if err := requireNonEmpty("username", username); err != nil {
		return nil, err
	}
	return s.Search(ctx, buildUserQuery("Name", username, false))
}

// SearchByUsernamePartial searches for users by partial username.
func (s *UserService) SearchByUsernamePartial(ctx context.Context, query string) (*SearchResult[User], error) {
	if err := requireNonEmpty("query", query); err != nil {
		return nil, err
	}
	return s.Search(ctx, buildUserQuery("Name", query, true))
}

// SearchByEmailExact searches for users by exact email address.
func (s *UserService) SearchByEmailExact(ctx context.Context, email string) (*SearchResult[User], error) {
	if err := requireNonEmpty("email", email); err != nil {
		return nil, err
	}
	return s.Search(ctx, buildUserQuery("EmailAddress", email, false))
}

// SearchByEmailPartial searches for users by partial email address.
func (s *UserService) SearchByEmailPartial(ctx context.Context, query string) (*SearchResult[User], error) {
	if err := requireNonEmpty("query", query); err != nil {
		return nil, err
	}
	return s.Search(ctx, buildUserQuery("EmailAddress", query, true))
}

// SearchByNameExact searches for users by exact full name.
func (s *UserService) SearchByNameExact(ctx context.Context, name string) (*SearchResult[User], error) {
	if err := requireNonEmpty("name", name); err != nil {
		return nil, err
	}
	return s.Search(ctx, buildUserQuery("RealName", name, false))
}

// SearchByNamePartial searches for users by partial full name.
func (s *UserService) SearchByNamePartial(ctx context.Context, query string) (*SearchResult[User], error) {
	if err := requireNonEmpty("query", query); err != nil {
		return nil, err
	}
	return s.Search(ctx, buildUserQuery("RealName", query, true))
}

// Update updates a user.
func (s *UserService) Update(ctx context.Context, id string, user *User) error {
	path := "/user/" + url.PathEscape(id)
	return s.client.request(ctx, "PUT", path, user, nil)
}

// Disable disables a user.
func (s *UserService) Disable(ctx context.Context, id string) error {
	path := "/user/" + url.PathEscape(id)
	return s.client.request(ctx, "DELETE", path, nil, nil)
}

// GetHistory fetches user history.
func (s *UserService) GetHistory(ctx context.Context, id string) ([]Transaction, error) {
	path := "/user/" + url.PathEscape(id) + "/history"
	var history []Transaction
	for path != "" {
		var result SearchResult[Transaction]
		if err := s.client.request(ctx, "GET", path, nil, &result); err != nil {
			return nil, err
		}
		result.Finalize()
		history = append(history, result.Items...)
		path = result.NextPage
	}
	return history, nil
}

// GetGroupMemberships fetches groups the user belongs to.
func (s *UserService) GetGroupMemberships(ctx context.Context, id string) ([]string, error) {
	path := "/user/" + url.PathEscape(id) + "/groups"
	// Response might be a list of groups.
	// Structure: SearchResult[Group]? But we don't have Group struct.
	// We can define a temporary struct or just use map[string]interface{}
	// Interface says returns []string (IDs or Names?)
	// Task T026: GetGroupMemberships
	// Let's assume it returns standard SearchResult of objects with ID/Name
	type groupStub struct {
		ID   string `json:"id"`
		Name string `json:"Name"`
	}
	var result SearchResult[groupStub]
	var groups []groupStub
	for path != "" {
		result = SearchResult[groupStub]{}
		if err := s.client.request(ctx, "GET", path, nil, &result); err != nil {
			return nil, err
		}
		result.Finalize()
		groups = append(groups, result.Items...)
		path = result.NextPage
	}
	names := make([]string, len(groups))
	for i, g := range groups {
		names[i] = g.Name
	}
	return names, nil
}

// AddToGroup adds a user to a group.
func (s *UserService) AddToGroup(ctx context.Context, userID, groupID string) error {
	path := "/user/" + url.PathEscape(userID) + "/groups"
	return s.client.request(ctx, "PUT", path, []string{groupID}, nil)
}

// RemoveFromGroup removes a user from a group.
func (s *UserService) RemoveFromGroup(ctx context.Context, userID, groupID string) error {
	path := "/user/" + url.PathEscape(userID) + "/group/" + url.PathEscape(groupID)
	return s.client.request(ctx, "DELETE", path, nil, nil)
}

// User represents a Request Tracker user.
type User struct {
	ID           string `json:"id,omitempty"`
	URL          string `json:"_url,omitempty"`
	Name         string `json:"Name,omitempty"`
	RealName     string `json:"RealName,omitempty"`
	EmailAddress string `json:"EmailAddress,omitempty"`
	Disabled     int    `json:"Disabled,omitempty"`
	Privileged   int    `json:"Privileged,omitempty"`
}

func buildUserQuery(field string, value string, partial bool) string {
	operator := "="
	if partial {
		operator = "LIKE"
		value = "%" + value + "%"
	}
	criteria := []map[string]string{{"field": field, "operator": operator, "value": value}}
	encoded, _ := json.Marshal(criteria)
	return string(encoded)
}
