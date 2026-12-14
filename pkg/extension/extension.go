package extension

import (
	"io/fs"
	"net/http"
)

// WebModule describes a third-party UI tab/page mounted into the Hub Web Dashboard.
// Assets are served at /ext/<ID>/ and automatically appear in the Hub navigation bar.
type WebModule struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	EntryPath   string `json:"entry_path"` // e.g. "/ext/bci/"
	Assets      fs.FS  `json:"-"`
}

// HubRegistrar is passed to extensions so third-party projects can mount custom
// backend API routes and frontend Web modules onto an AILoom Hub instance.
type HubRegistrar interface {
	RegisterHTTPRoute(pattern string, handler http.Handler)
	RegisterWebModule(mod WebModule) error
}

// HubExtension is implemented by downstream modules (e.g. BCI, IoT, enterprise billing)
// to extend AILoom Hub without forking or modifying AILoom core.
type HubExtension interface {
	Name() string
	Register(r HubRegistrar) error
}
