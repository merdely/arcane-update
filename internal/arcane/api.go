package arcane

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Agent is an Arcane environment (the local Docker host or a remote agent).
type Agent struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Enabled *bool  `json:"enabled"`
	Status  string `json:"status"`
}

// UpdateInfo is Arcane's registry-update status for an image.
type UpdateInfo struct {
	HasUpdate      bool   `json:"hasUpdate"`
	Blocked        bool   `json:"blocked"`
	UpdateType     string `json:"updateType"` // "digest", or "tag" when LatestVersion is a newer tag
	CurrentVersion string `json:"currentVersion"`
	LatestVersion  string `json:"latestVersion"`
	CurrentDigest  string `json:"currentDigest"`
	LatestDigest   string `json:"latestDigest"`
	Error          string `json:"error"`
}

// Container is an entry of the container list.
type Container struct {
	ID         string            `json:"id"`
	Names      []string          `json:"names"`
	Image      string            `json:"image"`
	ImageID    string            `json:"imageId"`
	State      string            `json:"state"`
	Labels     map[string]string `json:"labels"`
	UpdateInfo *UpdateInfo       `json:"updateInfo"`
}

// Name is the container's name without the leading slash.
func (c Container) Name() string {
	if len(c.Names) > 0 {
		return strings.TrimPrefix(c.Names[0], "/")
	}
	return c.ID
}

// RuntimeService links a compose service to one of its containers.
type RuntimeService struct {
	Name        string `json:"name"`
	ContainerID string `json:"containerId"`
}

// Project is a compose project.
type Project struct {
	ID              string           `json:"id"`
	Name            string           `json:"name"`
	DirName         string           `json:"dirName"`
	ComposeContent  string           `json:"composeContent"`
	RuntimeServices []RuntimeService `json:"runtimeServices"`
}

// Image is an entry of the image list.
type Image struct {
	ID       string   `json:"id"`
	RepoTags []string `json:"repoTags"`
	Repo     string   `json:"repo"`
	Tag      string   `json:"tag"`
}

// ScanSummary is the state of an image's latest vulnerability scan.
type ScanSummary struct {
	ImageID string `json:"imageId"`
	Status  string `json:"status"`
	Error   string `json:"error"`
	Summary *struct {
		Total int `json:"total"`
	} `json:"summary"`
}

// Vulnerability is one finding of a scan.
type Vulnerability struct {
	VulnerabilityID string `json:"vulnerabilityId"`
	PkgName         string `json:"pkgName"`
	FixedVersion    string `json:"fixedVersion"`
	Severity        string `json:"severity"`
	Class           string `json:"class"`
	Ignored         bool   `json:"ignored"`
}

// PatchOptions is the body of a Copacetic patch request.
type PatchOptions struct {
	Suffix string `json:"suffix,omitempty"`
	ScanID string `json:"scanId,omitempty"`
}

// PatchRecord is one entry of Arcane's patch history.
type PatchRecord struct {
	ID              string  `json:"id"`
	CreatedAt       string  `json:"createdAt"`
	Status          string  `json:"status"`
	OriginalRef     string  `json:"originalRef"`
	OriginalImageID string  `json:"originalImageId"`
	OriginalDigest  string  `json:"originalDigest"`
	PatchedRef      string  `json:"patchedRef"`
	PatchedImageID  string  `json:"patchedImageId"`
	PackagesUpdated *int    `json:"packagesUpdated"`
	Error           *string `json:"error"`
}

// DeployOptions is the optional body of a compose deploy.
type DeployOptions struct {
	PullPolicy    string `json:"pullPolicy,omitempty"`
	ForceRecreate bool   `json:"forceRecreate,omitempty"`
}

// UpdaterOptions scopes a run of Arcane's updater.
type UpdaterOptions struct {
	Type        string   `json:"type,omitempty"`
	ResourceIDs []string `json:"resourceIds,omitempty"`
}

// UpdaterItem is the updater's result for one resource.
type UpdaterItem struct {
	ResourceID   string `json:"resourceId"`
	ResourceName string `json:"resourceName"`
	ResourceType string `json:"resourceType"`
	Status       string `json:"status"`
	Error        string `json:"error"`
}

// UpdaterResult is the answer of an updater run.
type UpdaterResult struct {
	Items   []UpdaterItem `json:"items"`
	Updated int           `json:"updated"`
	Failed  int           `json:"failed"`
}

func agentPath(eid, rest string) string { return "/agents/" + url.PathEscape(eid) + rest }

// Agents lists every environment.
func (c *Client) Agents(ctx context.Context) ([]Agent, error) {
	var out []Agent
	return out, c.do(ctx, http.MethodGet, "/agents?limit=-1", nil, &out)
}

// Containers lists the agent's containers; withUpdates limits it to those with an update.
func (c *Client) Containers(ctx context.Context, eid string, withUpdates bool) ([]Container, error) {
	q := url.Values{"limit": {"-1"}}
	if withUpdates {
		q.Set("updates", "has_update")
	}
	var out []Container
	return out, c.do(ctx, http.MethodGet, agentPath(eid, "/containers?"+q.Encode()), nil, &out)
}

// ContainerImage returns the image reference a container was created from (Config.Image).
func (c *Client) ContainerImage(ctx context.Context, eid, cid string) (string, error) {
	var out struct {
		Image  string `json:"image"`
		Config struct {
			Image string `json:"image"`
		} `json:"config"`
	}
	if err := c.do(ctx, http.MethodGet, agentPath(eid, "/containers/"+url.PathEscape(cid)), nil, &out); err != nil {
		return "", err
	}
	if out.Config.Image != "" {
		return out.Config.Image, nil
	}
	return out.Image, nil
}

// UpdateContainer runs Arcane's updater for one standalone container.
func (c *Client) UpdateContainer(ctx context.Context, eid, cid string) (UpdaterResult, error) {
	var out UpdaterResult
	return out, c.do(ctx, http.MethodPost, agentPath(eid, "/containers/"+url.PathEscape(cid)+"/update"), nil, &out)
}

// RunUpdater runs Arcane's updater for the given resources.
func (c *Client) RunUpdater(ctx context.Context, eid string, opts UpdaterOptions) (UpdaterResult, error) {
	var out UpdaterResult
	return out, c.do(ctx, http.MethodPost, agentPath(eid, "/updater/run"), opts, &out)
}

// Projects lists the agent's compose projects.
func (c *Client) Projects(ctx context.Context, eid string) ([]Project, error) {
	var out []Project
	return out, c.do(ctx, http.MethodGet, agentPath(eid, "/projects?limit=-1"), nil, &out)
}

// ComposeContent returns the project's main compose file.
func (c *Client) ComposeContent(ctx context.Context, eid, pid string) (string, error) {
	var p Project
	err := c.do(ctx, http.MethodGet, agentPath(eid, "/projects/"+url.PathEscape(pid)+"/compose"), nil, &p)
	if err == nil && p.ComposeContent != "" {
		return p.ComposeContent, nil
	}
	if err2 := c.do(ctx, http.MethodGet, agentPath(eid, "/projects/"+url.PathEscape(pid)), nil, &p); err2 != nil && err == nil {
		err = err2
	}
	return p.ComposeContent, err
}

// SetComposeContent replaces the project's main compose file.
func (c *Client) SetComposeContent(ctx context.Context, eid, pid, content string) error {
	return c.do(ctx, http.MethodPatch, agentPath(eid, "/projects/"+url.PathEscape(pid)),
		map[string]string{"composeContent": content}, nil)
}

// Deploy runs a compose action ("up" or "redeploy") and waits for it to finish.
func (c *Client) Deploy(ctx context.Context, eid, pid, action string, opts *DeployOptions) error {
	var body any
	if opts != nil {
		body = opts
	}
	return c.stream(ctx, http.MethodPost,
		agentPath(eid, "/projects/"+url.PathEscape(pid)+"/deploy?"+url.Values{"action": {action}}.Encode()), body, nil)
}

// Images lists images matching search (Arcane's own matching; filter the result yourself).
func (c *Client) Images(ctx context.Context, eid, search string) ([]Image, error) {
	q := url.Values{"limit": {"-1"}}
	if search != "" {
		q.Set("search", search)
	}
	var out []Image
	return out, c.do(ctx, http.MethodGet, agentPath(eid, "/images?"+q.Encode()), nil, &out)
}

// Pull pulls an image on the agent and waits for it to finish.
func (c *Client) Pull(ctx context.Context, eid, ref string) error {
	return c.stream(ctx, http.MethodPost, agentPath(eid, "/images/pull"), map[string]string{"imageName": ref}, nil)
}

// CheckAllUpdates makes Arcane re-check every image against its registry.
func (c *Client) CheckAllUpdates(ctx context.Context, eid string) error {
	return c.do(ctx, http.MethodPost, agentPath(eid, "/images/updates/check?action=all"), struct{}{}, nil)
}

// CheckUpdate checks one image reference against its registry.
func (c *Client) CheckUpdate(ctx context.Context, eid, ref string) (UpdateInfo, error) {
	var out UpdateInfo
	return out, c.do(ctx, http.MethodGet, agentPath(eid, "/images/updates/check?"+url.Values{"imageRef": {ref}}.Encode()), nil, &out)
}

// Scan starts (or runs) a vulnerability scan of an image.
func (c *Client) Scan(ctx context.Context, eid, imageID string) error {
	return c.do(ctx, http.MethodPost, agentPath(eid, "/images/"+url.PathEscape(imageID)+"/vulnerabilities/scan"), nil, nil)
}

// ScanSummary returns the state of the image's latest scan.
func (c *Client) ScanSummary(ctx context.Context, eid, imageID string) (ScanSummary, error) {
	var out ScanSummary
	return out, c.do(ctx, http.MethodGet, agentPath(eid, "/images/"+url.PathEscape(imageID)+"/vulnerabilities/summary"), nil, &out)
}

// Vulnerabilities lists an image's findings; severity is an optional comma list.
func (c *Client) Vulnerabilities(ctx context.Context, eid, imageID, severity string) ([]Vulnerability, error) {
	q := url.Values{"limit": {"-1"}}
	if severity != "" {
		q.Set("severity", strings.ToUpper(severity))
	}
	var out []Vulnerability
	return out, c.do(ctx, http.MethodGet, agentPath(eid, "/images/"+url.PathEscape(imageID)+"/vulnerabilities/list?"+q.Encode()), nil, &out)
}

// Patch starts a Copacetic patch of an image. Arcane answers right away with the new
// record; follow it with Patches.
func (c *Client) Patch(ctx context.Context, eid, imageID string, opts PatchOptions) (PatchRecord, error) {
	var out PatchRecord
	return out, c.do(ctx, http.MethodPost, agentPath(eid, "/images/"+url.PathEscape(imageID)+"/patch"), opts, &out)
}

// Patches lists patch history, newest first; search filters by image name.
func (c *Client) Patches(ctx context.Context, eid, search string, limit int) ([]PatchRecord, error) {
	q := url.Values{"sort": {"createdAt"}, "order": {"desc"}}
	if limit <= 0 {
		limit = 50
	}
	q.Set("limit", strconv.Itoa(limit))
	if search != "" {
		q.Set("search", search)
	}
	var out []PatchRecord
	return out, c.do(ctx, http.MethodGet, agentPath(eid, "/images/patches?"+q.Encode()), nil, &out)
}
