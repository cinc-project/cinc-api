package cinc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// CookbookVersion is one version entry in a cookbook list.
type CookbookVersion struct {
	Version string `json:"version"`
	URL     string `json:"url"`
}

// CookbookListEntry is the list response value for one cookbook name.
type CookbookListEntry struct {
	URL      string            `json:"url"`
	Versions []CookbookVersion `json:"versions"`
}

// CookbookFileRef is one file reference in a cookbook version manifest.
type CookbookFileRef struct {
	Name        string `json:"name"`
	Path        string `json:"path"`
	Specificity string `json:"specificity"`
	Checksum    string `json:"checksum"`
	URL         string `json:"url"`
}

// CookbookMetadata is the cookbook's metadata block, as compiled from its
// metadata.rb/metadata.json and returned inside a cookbook version manifest.
// Every field is optional — older cookbooks and trimmed server responses may
// populate only some of them.
type CookbookMetadata struct {
	Name            string `json:"name,omitempty"`
	Version         string `json:"version,omitempty"`
	Description     string `json:"description,omitempty"`
	LongDescription string `json:"long_description,omitempty"`
	Maintainer      string `json:"maintainer,omitempty"`
	MaintainerEmail string `json:"maintainer_email,omitempty"`
	License         string `json:"license,omitempty"`
	SourceURL       string `json:"source_url,omitempty"`
	IssuesURL       string `json:"issues_url,omitempty"`
	Privacy         bool   `json:"privacy,omitempty"`

	// Constraint maps: key -> version constraint string (e.g. ">= 1.0.0").
	Dependencies map[string]string `json:"dependencies,omitempty"`
	Platforms    map[string]string `json:"platforms,omitempty"`
	Providing    map[string]string `json:"providing,omitempty"`
	// Recipes maps a recipe name to its human description.
	Recipes map[string]string `json:"recipes,omitempty"`

	// Attributes and Groupings are free-form nested structures kept as-is so
	// no information is lost; their inner shape is cookbook-defined.
	Attributes map[string]any `json:"attributes,omitempty"`
	Groupings  map[string]any `json:"groupings,omitempty"`

	// Version-constraint lists, each an array of constraint tokens
	// (e.g. [[">= 13.0", "< 19.0"]] for chef_versions).
	ChefVersions [][]string `json:"chef_versions,omitempty"`
	OhaiVersions [][]string `json:"ohai_versions,omitempty"`
	Gems         [][]string `json:"gems,omitempty"`

	// EagerLoadLibraries is true, false, or a glob string or list naming the
	// libraries chef-client loads eagerly; nil leaves Chef's default (true).
	// ParseMetadataRb stores a list as []string, JSON decoding as []any.
	EagerLoadLibraries any `json:"eager_load_libraries,omitempty"`
}

// Cookbook is a single cookbook version's manifest as returned by the server.
// A server returns files in one of two shapes: the flat AllFilesManifest
// ("all_files", server API version 2, which Get asks for) or the per-segment
// slices (the classic cookbook_version layout, returned at API version 0 or 1
// and by servers older than version 2). AllFiles merges whichever the server
// populated.
type Cookbook struct {
	CookbookName string `json:"cookbook_name"`
	Name         string `json:"name"`
	Version      string `json:"version"`
	// Frozen reports a version uploaded WithFreeze. The server refuses to
	// replace a frozen version unless the upload is WithForce, and a version
	// once frozen stays frozen.
	Frozen bool `json:"frozen?,omitempty"`

	// Metadata is the cookbook's compiled metadata (description, maintainer,
	// license, dependencies, …), returned by the server alongside the file
	// manifest. omitzero keeps an empty block out of any re-encoded manifest,
	// since omitempty does not elide a zero-valued nested struct.
	Metadata CookbookMetadata `json:"metadata,omitzero"`

	// AllFilesManifest is the flat "all_files" file list. Cookbooks uploaded by
	// this client use it, and a server that speaks API version 2 returns it on
	// Get. It holds every file, including those in no classic segment.
	AllFilesManifest []CookbookFileRef `json:"all_files,omitempty"`

	// Per-segment slices (classic cookbook_version layout), populated only by a
	// server that predates API version 2. They cannot hold a file outside the
	// nine segments.
	Files       []CookbookFileRef `json:"files"`
	Definitions []CookbookFileRef `json:"definitions"`
	Libraries   []CookbookFileRef `json:"libraries"`
	Attributes  []CookbookFileRef `json:"attributes"`
	Recipes     []CookbookFileRef `json:"recipes"`
	Providers   []CookbookFileRef `json:"providers"`
	Resources   []CookbookFileRef `json:"resources"`
	RootFiles   []CookbookFileRef `json:"root_files"`
	Templates   []CookbookFileRef `json:"templates"`
}

// AllFiles flattens the flat all_files manifest and all nine per-segment slices
// into a single slice, deduplicated by path.
//
// Most servers populate one shape or the other, but nothing guarantees it, and
// a file listed in both must still yield one entry: callers turn each entry
// into work (Download turns it into a file to fetch and write), so a duplicate
// means two writers for one path. The all_files entry wins, and within the
// per-segment slices the first occurrence does.
func (cb *Cookbook) AllFiles() []CookbookFileRef {
	total := len(cb.AllFilesManifest) +
		len(cb.Files) + len(cb.Definitions) + len(cb.Libraries) +
		len(cb.Attributes) + len(cb.Recipes) + len(cb.Providers) +
		len(cb.Resources) + len(cb.RootFiles) + len(cb.Templates)
	all := make([]CookbookFileRef, 0, total)
	seen := make(map[string]bool, total)
	add := func(refs []CookbookFileRef) {
		for _, ref := range refs {
			if seen[ref.Path] {
				continue
			}
			seen[ref.Path] = true
			all = append(all, ref)
		}
	}
	add(cb.AllFilesManifest)
	for _, seg := range [][]CookbookFileRef{
		cb.Files, cb.Definitions, cb.Libraries, cb.Attributes,
		cb.Recipes, cb.Providers, cb.Resources, cb.RootFiles, cb.Templates,
	} {
		add(seg)
	}
	return all
}

// cookbookFile is one file belonging to a cookbook being uploaded.
// Only the path and checksum are kept: content is streamed from disk at upload
// time, and only for files the sandbox says the server lacks.
type cookbookFile struct {
	name     string // path relative to the cookbook root, e.g. recipes/default.rb
	path     string // path on disk
	checksum string // hex MD5
}

// LocalCookbook is a cookbook assembled from disk, ready to upload. It
// records each file's path and checksum, not its content, so the files must
// still be on disk, unchanged, when it is uploaded; a file edited in between
// fails the upload's Content-MD5 check rather than sending new bytes under the
// old checksum.
// CookbookArtifacts.Upload sends it as a cookbook artifact version (chef_type
// "cookbook_artifact_version") under the identifier it is given;
// Cookbooks.Upload sends it as a plain version.
type LocalCookbook struct {
	Name       string
	Version    string
	identifier string // set on CookbookArtifacts.Upload's copy only

	// Metadata is sent as the manifest's metadata block, which Chef Server
	// requires and chef-client reads (dependencies, chef_version, …).
	// LocalCookbookFromDir fills it from the cookbook's metadata; callers may
	// amend it before uploading. Its Name and Version may be left empty — the
	// manifest fills them from Name and Version — but if set they must match,
	// since the server rejects metadata that disagrees with the URL.
	Metadata CookbookMetadata

	// nameFromDir records that LocalCookbookFromDir took Name from the
	// directory because the metadata did not declare one, so the name is a
	// guess that Policies.PushRevision may replace with the lock's.
	nameFromDir bool

	files []cookbookFile
}

// CookbooksService accesses the /cookbooks endpoints.
type CookbooksService struct{ client *Client }

// List returns every cookbook with only its latest version
// (GET /cookbooks). It is ListVersions(ctx, ""): the Chef Server lists one
// version per cookbook unless asked for more.
func (s *CookbooksService) List(ctx context.Context) (map[string]CookbookListEntry, *Response, error) {
	return s.ListVersions(ctx, "")
}

// ListVersions returns every cookbook with up to numVersions of its versions
// (GET /cookbooks?num_versions=N): "all" for every version, "n" for the n
// newest, or "" for the server default of one. Anything else is rejected
// before a request is sent. Each entry's versions are newest-first, compared
// with CompareCookbookVersions, whatever order the server sent them in.
func (s *CookbooksService) ListVersions(ctx context.Context, numVersions string) (map[string]CookbookListEntry, *Response, error) {
	return getCookbookList(ctx, s.client, s.client.orgPath("/cookbooks"), numVersions, 1)
}

// ListLatest returns the name->URL index of the latest version of each
// cookbook (GET /cookbooks/_latest).
func (s *CookbooksService) ListLatest(ctx context.Context) (map[string]string, *Response, error) {
	return do[map[string]string](ctx, s.client, "GET",
		s.client.orgPath("/cookbooks/"+LatestVersion), nil)
}

// ListRecipes returns every recipe in the latest version of each cookbook
// (GET /cookbooks/_recipes).
func (s *CookbooksService) ListRecipes(ctx context.Context) ([]string, *Response, error) {
	return do[[]string](ctx, s.client, "GET",
		s.client.orgPath("/cookbooks/_recipes"), nil)
}

// GetVersions returns the available versions of a single cookbook
// (GET /cookbooks/NAME), unwrapped from the server's single-key
// {name: {url, versions}} envelope. numVersions limits the versions returned:
// "" or "all" for every version, or "n" for the n newest; anything else is
// rejected before a request is sent. erchef ignores num_versions on this
// endpoint, so the client applies the limit. Versions are newest-first.
func (s *CookbooksService) GetVersions(ctx context.Context, name, numVersions string) (*CookbookListEntry, *Response, error) {
	m, resp, err := getCookbookList(ctx, s.client, s.client.orgPath("/cookbooks/"+esc(name)), numVersions, allVersions)
	if err != nil {
		return nil, resp, err
	}
	entry, ok := m[name]
	if !ok {
		return nil, resp, fmt.Errorf("cinc: cookbook %q missing from response", name)
	}
	return &entry, resp, nil
}

// Get retrieves a single cookbook version manifest. It asks for server API
// version 2 (manifestAPIVersion), so the files come back in AllFilesManifest:
// at version 0 or 1 Chef Server returns only the nine classic segments and
// drops every file outside them, such as ohai/ and compliance/.
func (s *CookbooksService) Get(ctx context.Context, name, version string) (*Cookbook, *Response, error) {
	cb, resp, err := do[Cookbook](withServerAPIVersion(ctx, manifestAPIVersion), s.client, "GET",
		s.client.orgPath("/cookbooks/"+esc(name)+"/"+esc(version)), nil)
	return ptrOrNil(cb, err), resp, err
}

// Delete removes a single cookbook version.
func (s *CookbooksService) Delete(ctx context.Context, name, version string) (*Response, error) {
	_, resp, err := do[map[string]any](ctx, s.client, "DELETE",
		s.client.orgPath("/cookbooks/"+esc(name)+"/"+esc(version)), nil)
	return resp, err
}

// CookbookUploadOption configures Cookbooks.Upload and
// CookbookArtifacts.Upload.
type CookbookUploadOption func(*uploadOptions)

type uploadOptions struct {
	freeze, force bool
	progress      func(path string)
}

// WithUploadProgress calls fn with each file's cookbook-relative path once
// it is uploaded. Files the server already holds are not sent and not
// reported. Files upload in parallel, so fn may be called from several
// goroutines at once.
func WithUploadProgress(fn func(path string)) CookbookUploadOption {
	return func(o *uploadOptions) { o.progress = fn }
}

// CookbookDownloadOption configures Cookbooks.Download and DownloadFiles.
type CookbookDownloadOption func(*downloadOptions)

type downloadOptions struct {
	progress func(path string)
}

// WithDownloadProgress calls fn with each file's cookbook-relative path once
// it is in place under the destination, whether it was fetched or was already
// there with the right checksum, so the calls add up to the manifest. Files
// download in parallel, so fn may be called from several goroutines at once.
func WithDownloadProgress(fn func(path string)) CookbookDownloadOption {
	return func(o *downloadOptions) { o.progress = fn }
}

// WithFreeze uploads the cookbook version frozen, as knife cookbook upload
// --freeze does: the server then refuses to replace it unless an upload is
// WithForce. Freezing cannot be undone.
func WithFreeze() CookbookUploadOption { return func(o *uploadOptions) { o.freeze = true } }

// WithForce replaces the version even if it is frozen, as knife cookbook
// upload --force does. It does not unfreeze it.
func WithForce() CookbookUploadOption { return func(o *uploadOptions) { o.force = true } }

// Upload uploads a LocalCookbook: sandbox -> file PUTs -> version manifest PUT.
//
// Replacing a frozen version without WithForce fails with an error matching
// ErrCookbookFrozen (and ErrConflict).
func (s *CookbooksService) Upload(ctx context.Context, cb *LocalCookbook, opts ...CookbookUploadOption) error {
	var o uploadOptions
	for _, opt := range opts {
		opt(&o)
	}
	err := uploadCookbook(ctx, s.client, "/cookbooks", cb, o)
	// erchef's only 409 for a version PUT names the frozen version
	// (chef_wm_cookbook_version conflict_message).
	if er, ok := errors.AsType[*ErrorResponse](err); ok && er.StatusCode == http.StatusConflict &&
		strings.Contains(er.ServerMessage(), "is frozen") {
		return fmt.Errorf("%w: %w", ErrCookbookFrozen, err)
	}
	return err
}

// Download fetches a cookbook version manifest and writes its files to
// destDir (see DownloadFiles). version may be LatestVersion. To learn the
// resolved version before choosing destDir, Get the manifest and pass it to
// DownloadFiles instead, which saves fetching it twice.
func (s *CookbooksService) Download(ctx context.Context, name, version, destDir string, opts ...CookbookDownloadOption) error {
	cb, _, err := s.Get(ctx, name, version)
	if err != nil {
		return fmt.Errorf("cinc: get cookbook manifest: %w", err)
	}
	return s.DownloadFiles(ctx, cb, destDir, opts...)
}

// DownloadFiles writes every file of an already-fetched cookbook manifest (a
// Cookbooks.Get or CookbookArtifacts.Get result) to destDir, recreating the
// path hierarchy. File content is fetched from the manifest's pre-signed
// bookshelf URLs using a plain (unsigned) HTTP GET, as uploads are sent; no
// API request is made. Each file is verified against the
// manifest's MD5 checksum and written atomically; files already in destDir
// with a matching checksum are skipped.
//
// Nothing is written outside destDir. Besides rejecting manifest paths that
// leave it, writes go through an os.Root on destDir: a symlink already under
// destDir may point elsewhere inside it, but one pointing out of it fails the
// download (a directory) or is replaced by the downloaded file (a file).
func (s *CookbooksService) DownloadFiles(ctx context.Context, cb *Cookbook, destDir string, opts ...CookbookDownloadOption) error {
	var o downloadOptions
	for _, opt := range opts {
		opt(&o)
	}
	if cb == nil {
		return fmt.Errorf("cinc: DownloadFiles: nil cookbook manifest")
	}
	// Resolve and validate every destination path up front (cheap, sequential)
	// so a traversal attempt fails fast before any file is fetched or written.
	refs := cb.AllFiles()
	type fileDownload struct{ url, rel, path, checksum string }
	jobs := make([]fileDownload, len(refs))
	for i, ref := range refs {
		rel := filepath.FromSlash(ref.Path)
		if !filepath.IsLocal(rel) {
			return fmt.Errorf("cinc: unsafe file path in cookbook manifest: %q", ref.Path)
		}
		jobs[i] = fileDownload{url: ref.URL, rel: rel, path: ref.Path, checksum: ref.Checksum}
	}
	// Two entries that land on one file would race two writers onto it, one
	// silently winning: refuse them before anything is written.
	seen := make(map[string]string, len(jobs))
	for _, j := range jobs {
		key := filepath.Clean(j.rel)
		if caseInsensitiveFS() {
			key = strings.ToLower(key)
		}
		if other, dup := seen[key]; dup {
			return fmt.Errorf("cinc: cookbook manifest paths %q and %q are the same file on this system", other, j.path)
		}
		seen[key] = j.path
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return fmt.Errorf("cinc: create dirs: %w", err)
	}
	// Every write goes through root, so a symlink already under destDir can
	// lead elsewhere inside it but never out of it: the manifest paths are
	// checked above, and the filesystem they land in is held to destDir here.
	root, err := os.OpenRoot(destDir)
	if err != nil {
		return fmt.Errorf("cinc: open %s: %w", destDir, err)
	}
	defer func() { _ = root.Close() }()
	// Cookbook files are independent and latency-bound; fetch them in parallel.
	return parallelForEach(ctx, jobs, func(ctx context.Context, j fileDownload) error {
		if err := s.client.downloadFile(ctx, root, j.url, j.rel, j.checksum); err != nil {
			return fmt.Errorf("cinc: download %s: %w", j.path, err)
		}
		if o.progress != nil {
			o.progress(j.path)
		}
		return nil
	})
}

// caseInsensitiveFS reports whether this platform's default filesystems fold
// case (macOS's APFS and HFS+, Windows's NTFS), so that paths differing only
// in case are one file.
func caseInsensitiveFS() bool {
	return runtime.GOOS == "darwin" || runtime.GOOS == "windows"
}

// downloadFile GETs a pre-signed bookshelf URL (no Chef signing) and writes
// the body to rel under root, creating parent directories as needed.
//
// checksum is the hex MD5 the cookbook manifest lists for the file. When set,
// a file already at rel with that digest is left alone and not fetched, and
// a fetched body that does not match it is rejected. The body is streamed to
// a temp file beside rel and renamed into place only once it is complete and
// verified, so a failed download never leaves a truncated or corrupt file at
// rel. An empty checksum disables both the skip and the check.
func (c *Client) downloadFile(ctx context.Context, root *os.Root, fileURL, rel, checksum string) error {
	if checksum != "" {
		if have, err := rootFileMD5Hex(root, rel); err == nil && strings.EqualFold(have, checksum) {
			return nil
		}
	}
	// Transient failures, including a body cut off mid-stream, are retried
	// (see doTransfer); writeVerified discards the partial temp file first.
	return c.doTransfer(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, "GET", fileURL, nil)
		if err != nil {
			return nil, fmt.Errorf("cinc: build download request: %w", err)
		}
		return req, nil
	}, func(resp *http.Response) error {
		if err := root.MkdirAll(filepath.Dir(rel), 0o755); err != nil {
			return fmt.Errorf("cinc: create dirs: %w", err)
		}
		return writeVerified(root, rel, wireReader{resp.Body}, checksum)
	})
}

// rootFileMD5Hex is fileMD5Hex for a file under root. A symlink leading out
// of root fails to open, so it never counts as an up-to-date copy.
func rootFileMD5Hex(root *os.Root, rel string) (string, error) {
	f, err := root.Open(rel)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }() // read-only: nothing to flush, nothing to lose
	return readerMD5Hex(f)
}

// writeVerified streams r into rel under root atomically: it writes to a temp
// file in rel's directory (so the final rename cannot cross filesystems),
// hashing as it goes, and renames it over rel only if the digest matches
// checksum (or checksum is empty). On any failure the temp file is removed
// and rel is untouched. The rename replaces whatever is at rel, a symlink
// included, rather than writing through it.
func writeVerified(root *os.Root, rel string, r io.Reader, checksum string) (err error) {
	tmpName, tmp, err := createTemp(root, rel)
	if err != nil {
		return fmt.Errorf("cinc: create temp file: %w", err)
	}
	defer func() {
		if err != nil {
			// Best-effort cleanup; the failure being returned is the one
			// the caller needs to see.
			_ = root.Remove(tmpName)
		}
	}()
	h := newMD5()
	_, err = io.Copy(io.MultiWriter(tmp, h), r)
	if err == nil {
		// Cookbook files are ordinary 0644 files whatever the umask. Chmod
		// the open file, not the name, so nothing can swap it in between.
		err = tmp.Chmod(0o644)
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("cinc: read file body: %w", err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); checksum != "" && !strings.EqualFold(got, checksum) {
		return fmt.Errorf("cinc: checksum mismatch: got md5 %s, manifest lists %q", got, checksum)
	}
	if err = root.Rename(tmpName, rel); err != nil {
		return fmt.Errorf("cinc: write file: %w", err)
	}
	return nil
}

// createTemp creates a new, empty file beside rel under root, named like
// os.CreateTemp names one, and returns its name relative to root. The name
// carries 60 random bits, so unlike os.CreateTemp it does not retry on a
// clash; O_EXCL still refuses one rather than reuse another file.
func createTemp(root *os.Root, rel string) (string, *os.File, error) {
	name := filepath.Join(filepath.Dir(rel), "."+filepath.Base(rel)+"."+rand.Text()[:12]+".tmp")
	f, err := root.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	return name, f, err
}

// manifestAPIVersion is the server API version cookbook and artifact
// manifests are sent and fetched at. The manifest lists files in the flat
// all_files form, which Chef Server only accepts from API version 2 on: at 0
// or 1 erchef validates the body against the per-segment schema and rejects
// the all_files key. On a GET at 0 or 1 erchef rebuilds the segments from the
// stored all_files and silently drops any file outside them
// (chef_cookbook_version:populate_segments), so the manifest is read at 2 too.
const manifestAPIVersion = "2"

// uploadCookbook implements the three-step upload, shared with cookbook_artifacts.
func uploadCookbook(ctx context.Context, c *Client, base string, cb *LocalCookbook, o uploadOptions) error {
	// Build the manifest first, so a cookbook that disagrees with itself
	// fails before anything is sent.
	manifest, err := cookbookManifest(cb)
	if err != nil {
		return err
	}
	if o.freeze {
		manifest["frozen?"] = true
	}
	hexes := make([]string, 0, len(cb.files))
	for _, f := range cb.files {
		hexes = append(hexes, f.checksum)
	}
	sb, _, err := c.createSandbox(ctx, hexes)
	if err != nil {
		return fmt.Errorf("cinc: create sandbox: %w", err)
	}
	// Collect the files the server actually needs, deduped by checksum so two
	// files with identical content don't both PUT to the same pre-signed URL.
	type uploadJob struct {
		url  string
		file cookbookFile
	}
	seen := make(map[string]bool, len(cb.files))
	var jobs []uploadJob
	for _, f := range cb.files {
		entry, needed := sb.Checksums[f.checksum]
		if !needed || !entry.NeedsUpload || seen[f.checksum] {
			continue
		}
		seen[f.checksum] = true
		jobs = append(jobs, uploadJob{url: entry.URL, file: f})
	}
	// Uploads are independent and latency-bound; run them in parallel.
	if err := parallelForEach(ctx, jobs, func(ctx context.Context, j uploadJob) error {
		if err := c.uploadFile(ctx, j.url, j.file); err != nil {
			return fmt.Errorf("cinc: upload %s: %w", j.file.name, err)
		}
		if o.progress != nil {
			o.progress(j.file.name)
		}
		return nil
	}); err != nil {
		return err
	}
	if _, err := c.commitSandbox(ctx, sb.ID); err != nil {
		return fmt.Errorf("cinc: commit sandbox: %w", err)
	}
	// Use Identifier for artifact uploads; Version for regular cookbooks.
	slug := cb.Version
	if cb.identifier != "" {
		slug = cb.identifier
	}
	path := c.orgPath(base + "/" + esc(cb.Name) + "/" + esc(slug))
	if o.force {
		path += "?force=true"
	}
	_, _, err = do[map[string]any](withServerAPIVersion(ctx, manifestAPIVersion), c, "PUT", path, manifest)
	if err != nil {
		return fmt.Errorf("cinc: put cookbook manifest: %w", err)
	}
	return nil
}

// cookbookManifest builds the version manifest body for an upload, as Chef's
// CookbookManifest#generate_manifest does. When cb.identifier is set it emits
// a cookbook artifact manifest (chef_type "cookbook_artifact_version");
// otherwise a plain version manifest.
//
// Both carry the metadata block with name and version matching the URL:
// erchef requires metadata.version to equal the URL version on a
// cookbook_version PUT, and chef-client builds an artifact's
// Chef::Cookbook::Metadata from it.
func cookbookManifest(cb *LocalCookbook) (map[string]any, error) {
	if cb.Version == "" {
		return nil, fmt.Errorf("cinc: cookbook %q has no version", cb.Name)
	}
	md := cb.Metadata
	if md.Name != "" && md.Name != cb.Name {
		return nil, fmt.Errorf("cinc: cookbook name %q does not match metadata name %q", cb.Name, md.Name)
	}
	if md.Version != "" && md.Version != cb.Version {
		return nil, fmt.Errorf("cinc: cookbook version %q does not match metadata version %q", cb.Version, md.Version)
	}
	md.Name, md.Version = cb.Name, cb.Version
	all := make([]map[string]any, 0, len(cb.files))
	for _, f := range cb.files {
		name, specificity := manifestFileName(f.name)
		all = append(all, map[string]any{
			"name": name, "path": f.name,
			"checksum": f.checksum, "specificity": specificity,
		})
	}
	if cb.identifier != "" {
		return map[string]any{
			"cookbook_name": cb.Name,
			"name":          cb.Name,
			"identifier":    cb.identifier,
			"version":       cb.Version,
			"metadata":      md,
			"all_files":     all,
			"chef_type":     "cookbook_artifact_version",
		}, nil
	}
	return map[string]any{
		"cookbook_name": cb.Name,
		"name":          cb.Name + "-" + cb.Version,
		"version":       cb.Version,
		"metadata":      md,
		"all_files":     all,
		"chef_type":     "cookbook_version",
	}, nil
}

// manifestFileName returns the manifest name and specificity of the file at
// cookbook-relative path rel, following Chef's
// CookbookManifest#parse_file_from_root_paths. chef-client files each entry
// under the segment before the name's first "/", so the name must carry it:
//
//   - a file at the cookbook root is "root_files/<file>", specificity "default";
//   - a deeper file is "<segment>/<basename>" (intermediate directories are
//     dropped from the name; the path keeps them);
//   - under templates/ and files/, a file directly in the segment has
//     specificity "root_default" and a deeper one takes the next directory
//     (e.g. "default", "ubuntu", "host-foo"); every other file is "default".
func manifestFileName(rel string) (name, specificity string) {
	parts := strings.Split(rel, "/")
	if len(parts) == 1 {
		return "root_files/" + rel, "default"
	}
	segment := parts[0]
	name = segment + "/" + parts[len(parts)-1]
	if segment == "templates" || segment == "files" {
		if len(parts) == 2 {
			return name, "root_default"
		}
		return name, parts[1]
	}
	return name, "default"
}

// LocalCookbookOption configures LocalCookbookFromDir.
type LocalCookbookOption func(*localCookbookOptions)

type localCookbookOptions struct {
	skipChefignore bool
}

// WithSkipChefignore makes LocalCookbookFromDir ignore chefignore: no chefignore
// is read, and files it would exclude are kept. Every other selection rule
// (root dot-directories, the chef-zero sentinel, symlinks, special files)
// still applies.
//
// Chef's loader always applies chefignore, and chef-cli has no way to turn
// it off, so the Identifiers of a cookbook loaded this way are not the
// Policyfile identifiers chef-cli would compute for it whenever chefignore
// excludes anything; do not write them into a Policyfile.lock.json. The
// option is for packaging a cookbook as-is, such as a Supermarket tarball.
func WithSkipChefignore() LocalCookbookOption {
	return func(o *localCookbookOptions) { o.skipChefignore = true }
}

// LocalCookbookFromDir walks a cookbook directory into a LocalCookbook ready to
// pass to CookbooksService.Upload (or, with an identifier,
// CookbookArtifactsService.Upload). It selects files the way Chef's
// CookbookVersionLoader does:
//
//   - directories at the cookbook root whose names begin with "." (.git,
//     .kitchen, …) are skipped; dotfiles, and dot-directories deeper down, are
//     kept;
//   - chef-zero's .uploaded-cookbook-version.json is skipped;
//   - files excluded by the applicable chefignore (see LoadChefignore, which
//     also searches parent directories) are skipped;
//   - a symlink to a regular file inside the cookbook is kept under its own
//     path; any other symlink (to a directory, to anything outside the
//     cookbook, or to nothing), and any special file, is skipped.
//
// Metadata comes from LoadCookbookMetadata: metadata.json when present
// (complete, as compiled by knife or Berkshelf), and otherwise a static parse
// of metadata.rb that recognizes only literal calls — see ParseMetadataRb for
// exactly which. Supply a metadata.json, or amend Metadata on the result, for
// anything computed in Ruby.
//
// The cookbook name is the metadata's name, falling back to the base name of
// dir made absolute, so "." names the cookbook after the working directory
// (Policies.PushRevision replaces that fallback with the cookbook lock's
// name). version is the version to upload as; when empty the metadata's
// version is used, and failing that Chef's default of "0.0.0". A version that
// differs from the one the metadata declares is an error, since the server
// would reject the mismatch, and so, when version is empty, is a metadata.rb
// that computes its version (ErrMetadataVersionNotLiteral), which would
// otherwise upload as 0.0.0. Every remaining regular file is checksummed as
// it is read; its content is not kept, but streamed from disk again by the
// upload. An empty directory is an error. The selected files are available
// from Files, and the Policyfile identifier over them from Identifiers. The
// WithSkipChefignore option keeps the files chefignore would drop.
func LocalCookbookFromDir(dir, version string, opts ...LocalCookbookOption) (*LocalCookbook, error) {
	var o localCookbookOptions
	for _, opt := range opts {
		opt(&o)
	}
	loaded, err := LoadCookbookMetadata(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		loaded, err = &CookbookMetadata{}, nil
	case errors.Is(err, ErrMetadataVersionNotLiteral) && version != "":
		// The caller has said which version this is.
		err = nil
	}
	if err != nil {
		return nil, err
	}
	md := *loaded
	nameFromDir := md.Name == ""
	if nameFromDir {
		md.Name = cookbookDirName(dir)
	}
	switch {
	case version == "" && md.Version == "":
		version = "0.0.0"
	case version == "":
		version = md.Version
	case md.Version != "" && md.Version != version:
		return nil, fmt.Errorf("cinc: version %q does not match metadata version %q in %s", version, md.Version, dir)
	}
	md.Version = version
	cb := &LocalCookbook{Name: md.Name, Version: version, Metadata: md, nameFromDir: nameFromDir}
	ignore := &Chefignore{}
	if !o.skipChefignore {
		if ignore, err = LoadChefignore(dir); err != nil {
			return nil, fmt.Errorf("cinc: read chefignore: %w", err)
		}
	}
	// The cookbook's real location: what the walk starts from, since WalkDir
	// does not follow a dir that is itself a symlink, and what tells whether a
	// symlink stays inside the cookbook.
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, fmt.Errorf("cinc: read cookbook dir: %w", err)
	}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		path = filepath.Join(dir, rel) // as the caller named the directory
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel == "." {
				return nil
			}
			// Chef skips dot-directories at the cookbook root, and never needs
			// to descend into a subtree whose every file is chefignored.
			if (!strings.Contains(rel, "/") && strings.HasPrefix(rel, ".")) || ignore.prunes(rel) {
				return fs.SkipDir
			}
			return nil
		}
		if d.Name() == uploadedCookbookVersionFile || ignore.Ignores(rel) {
			return nil
		}
		// Only regular files belong in a cookbook. A symlink to a regular
		// file inside the cookbook is kept under its own path, as Chef's
		// loader keeps it; one pointing out of the cookbook, at a
		// directory, or at nothing is skipped (see cookbookSymlinkTarget).
		if d.Type()&fs.ModeSymlink != 0 {
			if !cookbookSymlinkTarget(root, path) {
				return nil
			}
		} else if !d.Type().IsRegular() {
			return nil
		}
		// Stream the file through MD5 rather than holding it: the content is
		// read again at upload time only if the server turns out to need it.
		sum, err := fileMD5Hex(path)
		if err != nil {
			return err
		}
		cb.files = append(cb.files, cookbookFile{name: rel, path: path, checksum: sum})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("cinc: read cookbook dir: %w", err)
	}
	if len(cb.files) == 0 {
		return nil, fmt.Errorf("cinc: no files found in %s", dir)
	}
	// Byte order, as Chef compares paths; a walk visits "a/" before "a.rb".
	slices.SortFunc(cb.files, func(a, b cookbookFile) int { return strings.Compare(a.name, b.name) })
	return cb, nil
}

// cookbookDirName is the name a cookbook without a metadata name takes from
// its directory: the base name of dir made absolute, so a relative "." or
// ".." is named after the directory it refers to. Should the working
// directory be unreadable, it falls back to dir as given.
func cookbookDirName(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	return filepath.Base(dir)
}

// cookbookSymlinkTarget reports whether the symlink at path resolves to a
// regular file inside root (the cookbook's resolved directory). Chef's loader
// follows any link to a file (File.file?), but a link out of the cookbook
// would upload content from elsewhere on disk (a key, say) that nobody meant
// to publish, so only links that stay inside are followed. A dangling link,
// or one to a directory, is never followed: Find.find does not descend into
// linked directories either.
func cookbookSymlinkTarget(root, path string) bool {
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	info, err := os.Stat(target)
	return err == nil && info.Mode().IsRegular()
}

// uploadedCookbookVersionFile is written into cookbooks by chef-zero and is
// never part of the cookbook itself.
const uploadedCookbookVersionFile = ".uploaded-cookbook-version.json"
