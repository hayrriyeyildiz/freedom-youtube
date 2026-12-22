package main

// The protocol's types, as this source plugin uses them. Field names and meanings are defined in
// docs/source-protocol.md in the Orbuzo repository.

const protocolVersion = "1.0"

type sourceTypeInfo struct {
	Versions struct {
		Protocol   string `json:"protocol"`
		SourceType string `json:"source_type"`
	} `json:"versions"`
	About    about        `json:"about"`
	Features []string     `json:"features"`
	Options  []optionSpec `json:"options"`
}

type about struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Author      string `json:"author"`
	Description string `json:"description,omitempty"`
	URL         string `json:"url,omitempty"`
}

type optionSpec struct {
	Name        string   `json:"name"`
	Label       string   `json:"label"`
	Description string   `json:"description,omitempty"`
	Type        string   `json:"type"`
	Value       any      `json:"value,omitempty"`
	Required    bool     `json:"required,omitempty"`
	Choices     []choice `json:"choices,omitempty"` // for a "select"
}

// choice is one entry of a select option.
type choice struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

type status struct {
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
	URL     string `json:"url,omitempty"`
}

const (
	statusNotConfigured = "not_configured"
	statusReady         = "ready"
	statusUnavailable   = "unavailable"
)

// item is one row in the host's tree. See ids.go for what the ids look like.
type item struct {
	ID         string   `json:"id"`
	ParentID   *string  `json:"parent_id"` // null at the top, so no omitempty
	Label      string   `json:"label"`
	Type       string   `json:"type"`
	ItemsCount *int     `json:"items_count,omitempty"`
	Mime       string   `json:"mime,omitempty"`
	ModifiedAt string   `json:"modified_at,omitempty"`
	DurationMS *int64   `json:"duration_ms,omitempty"`
	Caps       []string `json:"caps,omitempty"`
	Meta       *meta    `json:"meta,omitempty"`
}

type meta struct {
	Title       string `json:"title,omitempty"`
	Author      string `json:"author,omitempty"`
	Language    string `json:"language,omitempty"`
	PublishedAt string `json:"published_at,omitempty"`
	Description string `json:"description,omitempty"`
}

const (
	typeFolder = "folder"
	typeFile   = "file"

	capCC  = "cc"
	capSTT = "stt"
)

type itemPage struct {
	Items      []item  `json:"items"`
	NextCursor *string `json:"next_cursor"`
}

type captionTrack struct {
	ID        string  `json:"id"`
	Language  *string `json:"language"`
	Label     string  `json:"label,omitempty"`
	Format    string  `json:"format"`
	Generated bool    `json:"generated"`
}

type downloaded struct {
	FileName string `json:"file_name"`
	Mime     string `json:"mime,omitempty"`
	Size     int64  `json:"size"`
}

// sinkSpec is where download sends a file: a one-time address the host opened for it.
type sinkSpec struct {
	Kind    string            `json:"kind"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
	MaxSize int64             `json:"max_size"`
}
