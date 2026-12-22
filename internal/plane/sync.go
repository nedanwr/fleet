package plane

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/nedanwr/fleet/internal/mcp"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/tools"
	"github.com/nedanwr/fleet/internal/xfer"
)

// fleet_sync and fleet_download move files between the machine the plane
// runs on (the user's main machine, where a local agent works) and nodes.

// localPath resolves a path on the plane's machine. Only local agents may
// name one: a remote agent's paths would mean nothing here, and its token
// must not open the plane machine's files.
func localPath(ctx context.Context, p, what string) (string, error) {
	if !localCaller(ctx) {
		return "", fmt.Errorf("%s reads and writes files on the plane's machine, so it is only available to local agents ('fleet plane mcp')", what)
	}
	switch {
	case p == "":
		return "", fmt.Errorf("a local path is required")
	case p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`):
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		p = filepath.Join(home, p[min(len(p), 2):])
	case !filepath.IsAbs(p):
		return "", fmt.Errorf("%q: use an absolute local path (the plane does not know your working directory)", p)
	}
	return filepath.Clean(p), nil
}

// --- fleet_sync ---

const descSync = `Push a local project directory, or a single file, to one or more nodes, honouring .gitignore (and .git/info/exclude); .git itself is never sent. Only files that differ are sent, so re-syncing after an edit is fast: sync, then build and test with fleet_exec or fleet_exec_many. By default files the source no longer has are deleted, but only at paths an earlier fleet_sync wrote, only in a destination fleet_sync created or found empty, and never ones the ignore rules cover. Files at other paths, such as ones that were already there or made on the node (build output, logs), are kept; the list is by path, so a file the node makes at a path an earlier sync wrote is deleted once the source no longer has it. Files named .fleet-sync, and anything named .fleet-parts, are never sent. Nodes before v0.1.0-beta.5 delete every file the source no longer has, except ignored ones, in a destination fleet_sync created or found empty. The default destination is the node's workspace/<source directory name>. A single file is sent whatever the ignore rules say, into the destination directory (default: the workspace) under its own name; delete does not apply, and a link to a file is refused. The node checks each file's hash before it replaces the old one. If the connection drops during a large file, sync again: the node tries to keep what arrived, in .fleet-parts in the destination, and one such file per sync continues from there. Nodes before v0.1.0-beta.6 start over and do not check the hash. source is a path on this machine; local agents only.`

type syncArgs struct {
	Source  string   `json:"source" req:"" desc:"Absolute local directory or file to push"`
	Node    string   `json:"node" desc:"Node hostname or ID"`
	Nodes   []string `json:"nodes" desc:"Several nodes at once: hostnames or IDs, \"all\", \"tag:<tag>\" or \"os:<os>\""`
	Dest    string   `json:"dest" desc:"Destination directory on the node; relative paths are under its workspace (default: workspace/<source name>, or the workspace for a file)"`
	Delete  *bool    `json:"delete" desc:"Delete files on the node that the source no longer has, only at paths an earlier fleet_sync wrote and only in a destination fleet_sync created or found empty (default true)"`
	Exclude []string `json:"exclude" desc:"Extra gitignore-style patterns to leave out"`
	DryRun  bool     `json:"dry_run" desc:"Report what would change without changing anything"`
}

func (p *Plane) toolSync(ctx context.Context, a *audit, args json.RawMessage) (*mcp.Result, error) {
	var req syncArgs
	if err := decode(args, &req); err != nil {
		return nil, err
	}
	src, err := localPath(ctx, req.Source, "fleet_sync")
	if err != nil {
		return nil, err
	}
	fi, err := os.Stat(src)
	if err != nil {
		return nil, err
	}
	if name := filepath.Base(src); !fi.IsDir() {
		if to, err := os.Readlink(src); err == nil {
			return nil, fmt.Errorf("%s is a link to %s; pass that file instead", src, to)
		} else if !fi.Mode().IsRegular() || strings.EqualFold(name, ".git") || xfer.IsMarker(name) {
			return nil, fmt.Errorf("%s is not a file fleet_sync sends", src)
		}
	}
	var targets []*target
	switch {
	case req.Node != "" && len(req.Nodes) > 0:
		return nil, errors.New("pass node or nodes, not both")
	case req.Node == "" && len(req.Nodes) == 0:
		return nil, errors.New("node (or nodes) is required; call fleet_machines to list nodes")
	case req.Node != "":
		t, err := p.online(ctx, a, req.Node)
		if err != nil {
			return nil, err
		}
		targets = []*target{t}
	default:
		if targets, err = p.selectNodes(ctx, req.Nodes); err != nil {
			return nil, err
		}
	}
	a.Command = "sync " + src
	if req.Dest != "" {
		a.Command += " -> " + req.Dest
	}
	if req.DryRun {
		a.Command += " (dry run)"
	}

	start := p.now()
	root, man := src, &tools.SyncManifest{}
	if fi.IsDir() {
		man, err = xfer.Scan(src, req.Exclude, &p.hashes)
	} else {
		root, req.Dest, req.Delete = filepath.Dir(src), cmp.Or(req.Dest, "."), new(bool)
		e := tools.SyncEntry{Path: filepath.Base(src), Size: fi.Size(), Exec: xfer.Executable(fi.Mode())}
		e.Hash, err = p.hashes.Hash(src, fi)
		man.Entries = []tools.SyncEntry{e}
		// The node need not walk all else in the destination. The name is
		// escaped character by character.
		man.Exclude = []string{"/*", "!/" + regexp.MustCompile(`(?s).`).ReplaceAllString(e.Path, `\$0`)}
	}
	if err != nil {
		return nil, fmt.Errorf("scanning %s: %v", src, err)
	}
	var mbuf bytes.Buffer
	pk, err := xfer.NewPacker(&mbuf, man)
	if err == nil {
		err = pk.Close()
	}
	if err != nil {
		return nil, err
	}
	scanned := p.now().Sub(start)
	p.log.Debug("sync source scanned", "source", src, "entries", len(man.Entries), "ms", scanned.Milliseconds())

	type outcome struct {
		text   string
		failed bool
		dur    int64
	}
	results := make([]outcome, len(targets))
	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Go(func() {
			s := p.now()
			text, err := p.syncNode(ctx, t, src, root, man, mbuf.Bytes(), req)
			if err != nil {
				text = fmt.Sprintf("%s: error: %v\n", t.Hostname, err)
			}
			results[i] = outcome{text, err != nil, p.now().Sub(s).Milliseconds()}
		})
	}
	wg.Wait()

	var w strings.Builder
	failed := 0
	for i, t := range targets {
		o := results[i]
		if o.failed {
			failed++
		}
		w.WriteString(o.text)
		if len(targets) > 1 {
			e := a.AuditEntry
			e.NodeID, e.Hostname, e.Identity, e.Duration = t.ID, t.Hostname, t.Profile.RunAs, o.dur
			if o.failed {
				e.Error = firstLine(p.scrubString(ctx, strings.TrimPrefix(o.text, t.Hostname+": error: ")))
			}
			a.extra = append(a.extra, e)
		}
	}
	if len(targets) == 1 && failed == 1 {
		return &mcp.Result{Text: w.String(), IsError: true}, nil
	}
	return &mcp.Result{Text: w.String(), IsError: failed == len(targets)}, nil
}

// syncNode plans and applies a sync to one node.
func (p *Plane) syncNode(ctx context.Context, t *target, src, root string, man *tools.SyncManifest, manifest []byte, args syncArgs) (string, error) {
	if !t.Online {
		return "", errors.New("offline")
	}
	start := p.now()
	del := args.Delete == nil || *args.Delete
	req := tools.SyncRequest{Action: tools.SyncPlan, Dest: args.Dest, Name: filepath.Base(src), Delete: del}
	var plan tools.SyncPlanResult
	if err := p.Call(ctx, t.ID, tools.Sync, req, bytes.NewReader(manifest), nil, &plan); err != nil {
		return "", callErr(t, err)
	}
	files := make(map[string]tools.SyncEntry, len(man.Entries))
	for _, e := range man.Entries {
		files[e.Path] = e
	}
	var need int64
	for _, rel := range plan.Need {
		e, ok := files[rel]
		if !ok {
			return "", fmt.Errorf("%s: asked for %q, which is not in the source manifest", t.Hostname, rel)
		}
		need += e.Size
	}
	// The node rereads a resumed file to check its hash. It goes last, as
	// what follows it would stall meanwhile.
	if i := slices.Index(plan.Need, plan.Resume); i >= 0 && plan.Offset > 0 && plan.Offset <= files[plan.Resume].Size {
		plan.Need = append(slices.Delete(plan.Need, i, i+1), plan.Resume)
		need -= plan.Offset
	} else {
		plan.Resume = ""
	}

	var w strings.Builder
	head := func(verb string) {
		fmt.Fprintf(&w, "%s: %s %s -> %s in %s\n", t.Hostname, verb, src, plan.Dest, ms(p.now().Sub(start).Milliseconds()))
	}
	counts := func(sent, removed string, n int) {
		fmt.Fprintf(&w, "  %s file(s) %s (%s), %s %s, %s unchanged\n",
			num(len(plan.Need)), sent, humanSize(need)+"B", num(n), removed, num(plan.Unchanged))
	}
	tail := func() {
		listPaths(&w, "sent", plan.Need)
		if plan.Resume != "" {
			fmt.Fprintf(&w, "  resumed: %s, of which the node had %sB\n", plan.Resume, humanSize(plan.Offset))
		}
		listPaths(&w, "deleted", plan.Remove)
		if plan.Kept > 0 {
			why := "fleet_sync did not write them, or wrote them before it kept a list"
			switch {
			case !del:
				why = "delete is off"
			case !plan.Managed:
				why = "the destination was not created by fleet_sync nor empty when it first synced there, so nothing is deleted there"
			}
			fmt.Fprintf(&w, "  %s file(s) on the node are not in the source and were left in place (%s)\n", num(plan.Kept), why)
		}
		if plan.Unlisted {
			fmt.Fprintf(&w, "  an older fleet-node synced here without listing the files it wrote: files already here are not deleted unless a later sync writes them again\n")
		}
	}
	if args.DryRun {
		head("would sync")
		counts("to send", "to delete", len(plan.Remove))
		tail()
		return w.String(), nil
	}
	if len(plan.Need) == 0 && len(plan.Remove) == 0 {
		head("up to date")
		fmt.Fprintf(&w, "  %s file(s) unchanged\n", num(plan.Unchanged))
		tail()
		return w.String(), nil
	}

	pr, pw := io.Pipe()
	tr, ticket, end := p.newTransfer(ctx, "", t.ID)
	defer end()
	var parts func(*os.File, int64, int64) error
	if ticket != "" {
		parts = tr.serve()
		// These go last, also after a resumed file whose rest is smaller:
		// only their entries wait while the node rereads that one.
		big := func(rel string) int {
			if inParts(files, plan, rel) {
				return 1
			}
			return 0
		}
		slices.SortStableFunc(plan.Need, func(a, b string) int { return big(a) - big(b) })
	}
	go func() {
		bw := bufio.NewWriterSize(pw, inputChunk)
		pw.CloseWithError(cmp.Or(packFiles(bw, root, man, files, plan, parts), bw.Flush()))
	}()
	var res tools.SyncResult
	req = tools.SyncRequest{Action: tools.SyncApply, Dest: plan.Dest, Delete: del, Ticket: ticket}
	err := p.Call(ctx, t.ID, tools.Sync, req, pr, nil, &res)
	pr.CloseWithError(errors.New("sync finished")) // stop the packer if the node gave up early
	if err != nil {
		// A hash may be outdated: a file can change and keep its size and time.
		for _, rel := range plan.Need {
			p.hashes.Forget(filepath.Join(root, filepath.FromSlash(rel)))
		}
		return "", callErr(t, err)
	}
	head("synced")
	counts("sent", "deleted", res.Removed)
	tail()
	for _, s := range res.Skipped {
		fmt.Fprintf(&w, "  skipped: %s\n", s)
	}
	return w.String(), nil
}

// inParts reports whether what the node needs of rel is big enough for parts.
func inParts(files map[string]tools.SyncEntry, plan tools.SyncPlanResult, rel string) bool {
	size := files[rel].Size
	if rel == plan.Resume {
		size -= plan.Offset
	}
	return size >= xfer.PartsFrom
}

// packFiles writes the apply stream: deletions, then the files the node
// needs, of which parts, if set, sends the big ones at the end.
func packFiles(w io.Writer, root string, man *tools.SyncManifest, files map[string]tools.SyncEntry, plan tools.SyncPlanResult, parts func(*os.File, int64, int64) error) error {
	pk, err := xfer.NewPacker(w, tools.SyncApplyHeader{Remove: plan.Remove, Ignore: man.Ignore, Exclude: man.Exclude})
	if err != nil {
		return err
	}
	for _, rel := range plan.Need {
		if inParts(files, plan, rel) {
			pk.Parts = parts
		}
		var off int64
		if rel == plan.Resume {
			off = plan.Offset
		}
		if _, err := pk.AddFrom(rel, filepath.Join(root, filepath.FromSlash(rel)), off, files[rel]); err != nil {
			return fmt.Errorf("sending %s: %v", rel, err)
		}
	}
	return pk.Close()
}

// listPaths lists a few paths under a label.
func listPaths(w *strings.Builder, label string, paths []string) {
	const show = 20
	if len(paths) == 0 {
		return
	}
	fmt.Fprintf(w, "  %s: %s", label, strings.Join(paths[:min(len(paths), show)], ", "))
	if len(paths) > show {
		fmt.Fprintf(w, " … and %d more", len(paths)-show)
	}
	w.WriteByte('\n')
}

// --- fleet_download ---

const descDownload = `Pull a file or directory from a node to this machine, such as build artifacts, test reports or logs. A directory is copied recursively into dest (existing files there are overwritten, others kept); a file is written to dest, or into dest if it is an existing directory. dest is an absolute path on this machine; local agents only. Relative node paths are under the node's workspace.`

type downloadArgs struct {
	nodeArg
	Path    string   `json:"path" req:"" desc:"File or directory on the node"`
	Dest    string   `json:"dest" req:"" desc:"Absolute local path to write to"`
	Exclude []string `json:"exclude" desc:"Gitignore-style patterns to leave out of a directory"`
	MaxMB   float64  `json:"max_mb" desc:"Fail if the content exceeds this many MB (default 1024, max 16384)"`
}

func (p *Plane) toolDownload(ctx context.Context, a *audit, args json.RawMessage) (*mcp.Result, error) {
	var req downloadArgs
	if err := decode(args, &req); err != nil {
		return nil, err
	}
	dest, err := localPath(ctx, req.Dest, "fleet_download")
	if err != nil {
		return nil, err
	}
	t, err := p.online(ctx, a, req.Node)
	if err != nil {
		return nil, err
	}
	a.Command = fmt.Sprintf("download %s -> %s", req.Path, dest)
	limit := int64(req.MaxMB * (1 << 20))
	if limit <= 0 {
		limit = tools.DefaultDownloadSize
	}

	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pr, pw := io.Pipe()
	type extracted struct {
		files, skipped []string
		root           string
		err            error
	}
	done := make(chan extracted, 1)
	tr, ticket, end := p.newTransfer(cctx, t.ID, "")
	defer end()
	fetch := tr.receive()
	go func() {
		files, skipped, root, err := xfer.ExtractDownload(pr, dest, limit, fetch)
		if err != nil {
			pr.CloseWithError(err)
			cancel() // stop the node sending
		} else {
			io.Copy(io.Discard, pr) //nolint:errcheck // drain anything after the archive
		}
		done <- extracted{files, skipped, root, err}
	}()
	var res tools.DownloadResult
	wire := tools.DownloadRequest{Path: req.Path, Exclude: req.Exclude, MaxBytes: limit, Ticket: ticket}
	err = p.Call(cctx, t.ID, tools.Download, wire, nil, func(ch proto.Channel, data []byte) {
		if ch == proto.ChannelData {
			pw.Write(data) //nolint:errcheck // a failed extraction reports itself
		}
	}, &res)
	pw.CloseWithError(err)
	end() // parts still missing do not come any more
	x := <-done
	ourCancel := x.err != nil && ctx.Err() == nil && errors.Is(err, context.Canceled)
	if err != nil && !ourCancel {
		return nil, callErr(t, err)
	}
	if x.err != nil {
		return nil, fmt.Errorf("writing %s: %v", dest, x.err)
	}
	var w strings.Builder
	what := "file"
	if res.Dir || len(x.files) == 0 {
		what = fmt.Sprintf("%d file(s)", len(x.files))
	}
	fmt.Fprintf(&w, "Downloaded %s:%s -> %s (%s, %sB)\n", t.Hostname, res.Path, x.root, what, humanSize(res.Bytes))
	if res.Dir {
		listPaths(&w, "files", x.files)
	}
	for _, s := range append(res.Skipped, x.skipped...) {
		fmt.Fprintf(&w, "  skipped: %s\n", s)
	}
	return mcp.Text(w.String()), nil
}

// --- fleet_copy ---

const descCopy = `Copy a file or directory from one node to another. path is on the from node and dest on the to node; relative paths are under that node's workspace. The data streams through the plane without being stored there. dest is treated as fleet_download treats it: a directory is copied recursively into dest (existing files there are overwritten, others kept; a file where a directory goes is an error); a file is written to dest, or into dest if that is an existing directory (dest's parent must exist). .git directories, empty subdirectories and files named .fleet-sync, in any letter case, are left out of a directory copy; a .fleet-sync given as path is still copied. On Unix-like nodes files keep only their executable bit (written 0644 or 0755); on Windows they get the folder's default permissions. Symlinks inside a directory are copied as links; if path itself is a symlink, a directory it points to has its contents copied, while a link to a file is copied as the link. A link whose target is absolute or may lead outside dest is left out, and so are links a Windows to node cannot create; both are listed as skipped. To copy within one node, use cp (Copy-Item on Windows) with fleet_exec. If a copy fails partway, files already written stay.`

type copyArgs struct {
	From    string   `json:"from" req:"" desc:"Source node hostname or ID"`
	Path    string   `json:"path" req:"" desc:"File or directory on the from node"`
	To      string   `json:"to" req:"" desc:"Destination node hostname or ID, another node than from"`
	Dest    string   `json:"dest" req:"" desc:"Path on the to node to write to"`
	Exclude []string `json:"exclude" desc:"Gitignore-style patterns to leave out of a directory"`
	MaxMB   float64  `json:"max_mb" desc:"Fail if the content exceeds this many MB (default 1024, max 16384)"`
}

func (p *Plane) toolCopy(ctx context.Context, a *audit, args json.RawMessage) (*mcp.Result, error) {
	var req copyArgs
	if err := decode(args, &req); err != nil {
		return nil, err
	}
	from, err := p.online(ctx, a, req.From)
	if err != nil {
		return nil, err
	}
	to, err := p.online(ctx, a, req.To)
	if err != nil {
		return nil, err
	}
	a.Command = fmt.Sprintf("copy %s:%s -> %s:%s", from.Hostname, req.Path, to.Hostname, req.Dest)
	if from.ID == to.ID {
		return nil, fmt.Errorf("%s is both the source and the destination; fleet_copy copies between two nodes. To copy within one node, run cp (Copy-Item on Windows) with fleet_exec", from.Hostname)
	}
	limit := int64(req.MaxMB * (1 << 20))
	if limit <= 0 {
		limit = tools.DefaultDownloadSize
	}
	res, got, err := p.copy(ctx, from, to, req, limit)
	// One record per node, so the copy shows up under both.
	for _, t := range []*target{from, to} {
		e := a.AuditEntry
		e.NodeID, e.Hostname, e.Identity = t.ID, t.Hostname, t.Profile.RunAs
		if err != nil {
			e.Error = firstLine(err.Error())
		}
		a.extra = append(a.extra, e)
	}
	if err != nil {
		return nil, err
	}
	var w strings.Builder
	what := "file"
	if res.Dir || got.Files == 0 {
		what = fmt.Sprintf("%d file(s)", got.Files)
	}
	fmt.Fprintf(&w, "Copied %s:%s -> %s:%s (%s, %sB)\n", from.Hostname, res.Path, to.Hostname, got.Path, what, humanSize(res.Bytes))
	for _, s := range append(res.Skipped, got.Skipped...) {
		fmt.Fprintf(&w, "  skipped: %s\n", s)
	}
	return mcp.Text(w.String()), nil
}

// copy streams a download from one node into the other's receiving end.
func (p *Plane) copy(ctx context.Context, from, to *target, req copyArgs, limit int64) (tools.DownloadResult, tools.CopyResult, error) {
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pr, pw := io.Pipe()
	tr, ticket, end := p.newTransfer(cctx, from.ID, to.ID)
	defer end()
	sent := tr.relay()
	var got tools.CopyResult
	done := make(chan error, 1)
	go func() {
		err := p.Call(cctx, to.ID, tools.Copy, tools.CopyRequest{Dest: req.Dest, MaxBytes: limit, Ticket: ticket}, pr, nil, &got)
		pr.Close() // stop the source if the destination gave up
		if err != nil {
			cancel()
		}
		done <- err
	}()
	var res tools.DownloadResult
	wire := tools.DownloadRequest{Path: req.Path, Exclude: req.Exclude, MaxBytes: limit, Ticket: ticket}
	err := p.Call(cctx, from.ID, tools.Download, wire, nil, func(ch proto.Channel, data []byte) {
		if ch == proto.ChannelData {
			pw.Write(data) //nolint:errcheck // a failed destination reports itself
		}
	}, &res)
	pw.CloseWithError(err)
	sent()
	rerr := <-done
	if err != nil && (rerr == nil || ctx.Err() != nil || !errors.Is(err, context.Canceled)) {
		return res, got, callErr(from, err)
	}
	return res, got, callErr(to, rerr)
}
