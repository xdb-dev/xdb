package main

import (
	"context"
	"flag"
	"strconv"
	"strings"

	"github.com/xdb-dev/xdb"
)

// resolveLinkTriple resolves (src, edge, dst) from either explicit flags
// (--src, --edge, --dst) or 3 positional arguments, rejecting mixed forms.
func resolveLinkTriple(srcFlag, edgeFlag, dstFlag string, args []string, usage string) (string, string, string, error) {
	anyFlag := srcFlag != "" || edgeFlag != "" || dstFlag != ""
	if anyFlag {
		if len(args) > 0 {
			return "", "", "", usageErr("pass --src, --edge, --dst as flags or positionally, not mixed")
		}
		if srcFlag == "" || edgeFlag == "" || dstFlag == "" {
			return "", "", "", usageErr("usage: %s", usage)
		}
		return srcFlag, edgeFlag, dstFlag, nil
	}
	if len(args) != 3 {
		return "", "", "", usageErr("usage: %s", usage)
	}
	return args[0], args[1], args[2], nil
}

// resolveURIEdge resolves (uri, edge) from either (--uri, --edge) or 2
// positional arguments, rejecting mixed forms.
func resolveURIEdge(uriFlag, edgeFlag string, args []string, usage string) (string, string, error) {
	anyFlag := uriFlag != "" || edgeFlag != ""
	if anyFlag {
		if len(args) > 0 {
			return "", "", usageErr("pass --uri and --edge as flags or positionally, not mixed")
		}
		if uriFlag == "" || edgeFlag == "" {
			return "", "", usageErr("usage: %s", usage)
		}
		return uriFlag, edgeFlag, nil
	}
	if len(args) != 2 {
		return "", "", usageErr("usage: %s", usage)
	}
	return args[0], args[1], nil
}

var cmdLink = command{
	name:    "link",
	args:    "[--src <uri> --edge <name> --dst <uri>] [-]",
	summary: "Link src to dst along an edge declared on the schema of src",
	maxArgs: 4,
	setup: func(fs *flag.FlagSet) runFunc {
		srcFlag := fs.String("src", "", "source record URI, e.g. posts/p-1")
		edgeFlag := fs.String("edge", "", "edge name declared on src's schema, e.g. tags")
		dstFlag := fs.String("dst", "", "destination record URI, e.g. tags/go")
		body := addPayloadFlags(fs)

		return func(ctx context.Context, a *app, args []string) error {
			data, rest, err := body.read(a, args)
			if err != nil {
				return err
			}
			src, edge, dst, err := resolveLinkTriple(*srcFlag, *edgeFlag, *dstFlag, rest, "xdb link --src <uri> --edge <name> --dst <uri> [-] [flags]")
			if err != nil {
				return err
			}

			var opts []xdb.LinkOption
			if data != nil {
				props, err := propsFromJSON(data)
				if err != nil {
					return err
				}
				opts = append(opts, props)
			}

			store, err := a.open()
			if err != nil {
				return err
			}

			if err := store.Link(ctx, src, edge, dst, opts...); err != nil {
				return err
			}
			return a.emitEdge(src, edge, dst, "linked")
		}
	},
}

var cmdUnlink = command{
	name:    "unlink",
	args:    "[--src <uri> --edge <name> --dst <uri>]",
	summary: "Remove the link from src to dst along an edge",
	maxArgs: 3,
	setup: func(fs *flag.FlagSet) runFunc {
		srcFlag := fs.String("src", "", "source record URI, e.g. posts/p-1")
		edgeFlag := fs.String("edge", "", "edge name declared on src's schema, e.g. tags")
		dstFlag := fs.String("dst", "", "destination record URI, e.g. tags/go")

		return func(ctx context.Context, a *app, args []string) error {
			src, edge, dst, err := resolveLinkTriple(*srcFlag, *edgeFlag, *dstFlag, args, "xdb unlink --src <uri> --edge <name> --dst <uri>")
			if err != nil {
				return err
			}

			store, err := a.open()
			if err != nil {
				return err
			}

			if err := store.Unlink(ctx, src, edge, dst); err != nil {
				return err
			}
			return a.emitEdge(src, edge, dst, "unlinked")
		}
	},
}

// emitEdge writes the result of link or unlink. done is the key that marks
// the action, such as "linked".
func (a *app) emitEdge(src, edge, dst, done string) error {
	result := object{
		{"src", fullURI(src)},
		{"edge", edge},
		{"dst", fullURI(dst)},
		{done, true},
	}
	return a.emit(result, func() *table {
		line := strings.Join([]string{done, fullURI(src), edge, fullURI(dst)}, " ")
		return &table{rows: [][]string{{line}}}
	})
}

// fullURI formats raw as a full xdb:// URI when it parses.
func fullURI(raw string) string {
	u, err := xdb.ParseURI(raw)
	if err != nil {
		return raw
	}
	return u.String()
}

var cmdLinks = command{
	name:    "links",
	args:    "[--uri <uri> --edge <edge|schema.edge>]",
	summary: "List the outbound links of uri, or the inbound links with --in",
	maxArgs: 2,
	setup: func(fs *flag.FlagSet) runFunc {
		uriFlag := fs.String("uri", "", "record URI, e.g. posts/p-1 or tags/go")
		edgeFlag := fs.String("edge", "", "edge name (outbound) or schema.edge (with --in)")
		inbound := fs.Bool("in", false, "list inbound links; the edge is schema.edge or ns/schema.edge")
		withRecords := fs.Bool("include-records", false, "hydrate each link with the linked record")
		query := addListFlags(fs)

		return func(ctx context.Context, a *app, args []string) error {
			uri, edge, err := resolveURIEdge(*uriFlag, *edgeFlag, args, "xdb links --uri <uri> --edge <edge|schema.edge> [flags]")
			if err != nil {
				return err
			}
			if *inbound && !strings.Contains(edge, ".") {
				return usageErr("--in needs the edge as schema.edge, e.g. posts.tags")
			}

			opts := query.options()
			if *withRecords {
				opts = append(opts, xdb.IncludeRecords)
			}

			store, err := a.open()
			if err != nil {
				return err
			}

			list := store.Neighbors
			if *inbound {
				list = store.Backlinks
			}

			p, err := list(ctx, uri, edge, opts...)
			if err != nil {
				return err
			}
			return a.emitLinks(p)
		}
	},
}

func (a *app) emitLinks(p xdb.Page[xdb.Link]) error {
	var links []xdb.Link
	items := make([]any, 0, p.Len())
	for l := range p.All() {
		obj, err := linkObject(l)
		if err != nil {
			return err
		}
		links = append(links, l)
		items = append(items, obj)
	}
	return a.emitList(items, pageMeta(p), func() *table { return linksTable(links) })
}

var cmdWalk = command{
	name:    "walk",
	args:    "[--uri <uri> --edge <name>]",
	summary: "Walk an edge from uri over many hops; each record appears once at its least depth",
	maxArgs: 2,
	setup: func(fs *flag.FlagSet) runFunc {
		uriFlag := fs.String("uri", "", "starting record URI, e.g. tasks/t-1")
		edgeFlag := fs.String("edge", "", "edge name to walk, e.g. blocks")
		depth := fs.Int("depth", 0, "maximum hops (0 = store default of 16)")

		return func(ctx context.Context, a *app, args []string) error {
			uri, edge, err := resolveURIEdge(*uriFlag, *edgeFlag, args, "xdb walk --uri <uri> --edge <name> [flags]")
			if err != nil {
				return err
			}

			store, err := a.open()
			if err != nil {
				return err
			}

			var opts []xdb.WalkOption
			if *depth > 0 {
				opts = append(opts, xdb.MaxDepth(*depth))
			}

			nodes, err := store.Walk(ctx, uri, edge, opts...)
			if err != nil {
				return err
			}

			items := make([]any, 0, len(nodes))
			render := &table{header: []string{"DEPTH", "URI"}}
			for _, n := range nodes {
				items = append(items, object{
					{"uri", n.URI().String()},
					{"depth", n.Depth()},
				})
				render.add(strconv.Itoa(n.Depth()), n.URI().String())
			}
			return a.emitList(items, nil, func() *table { return render })
		}
	},
}

var cmdWatch = command{
	name:    "watch",
	args:    "[--uri <uri>]",
	summary: "Stream change events under a namespace, schema, or record as NDJSON",
	maxArgs: 1,
	setup: func(fs *flag.FlagSet) runFunc {
		uriFlag := fs.String("uri", "", "namespace, schema, or record URI to watch (empty = default namespace)")
		since := fs.String("since", "", "resume after the cursor of an earlier event")
		filter := fs.String("filter", "", `stream only events whose attributes match a JSON query filter, e.g. '{"status":"published"}'`)
		includeLogs := fs.Bool("include-logs", false, "with a namespace, also stream the records of its log schemas")

		return func(ctx context.Context, a *app, args []string) error {
			scope, err := resolveURI(*uriFlag, args, false, "xdb watch [--uri <uri>] [flags]")
			if err != nil {
				return err
			}

			store, err := a.open()
			if err != nil {
				return err
			}

			var opts []xdb.WatchOption
			if *since != "" {
				opts = append(opts, xdb.Since(*since))
			}
			if *filter != "" {
				opts = append(opts, xdb.FilterJSON(*filter))
			}
			if *includeLogs {
				opts = append(opts, xdb.IncludeLogs)
			}

			for ev, err := range store.Watch(ctx, scope, opts...) {
				if ctx.Err() != nil {
					return nil
				}
				if err != nil {
					return err
				}
				if err := writeJSON(a.stdout, ev, false); err != nil {
					return err
				}
			}
			return nil
		}
	},
}
