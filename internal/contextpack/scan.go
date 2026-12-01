package contextpack

import (
	"bytes"
	"context"

	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/storer"

	"github.com/home-operations/kritika/internal/chunk"
)

// scanParts searches each parseable head file once and parses only files
// containing identifiers wanted by a part. Builders share trees and options,
// but retain their own candidate selection and output budgets.
func scanParts(ctx context.Context, builders []*builder, stats *Stats) error {
	type lookup struct {
		builder *builder
		changed bool
	}
	wanted := map[string][]lookup{}
	for _, b := range builders {
		b.definitions, b.callers = map[string]*candidates{}, map[string]*candidates{}
		for _, id := range b.identifiers {
			wanted[id] = append(wanted[id], lookup{builder: b})
		}
		for _, id := range b.changedSymbols {
			wanted[id] = append(wanted[id], lookup{builder: b, changed: true})
		}
	}
	if len(wanted) == 0 || builders[0].in.Head == nil {
		return ctx.Err()
	}
	type scanWork struct {
		hits  []hit
		decls []*chunk.Decl
	}
	b := builders[0]
	workers := parseWorkers()
	stats.Workers = workers
	var filesScanned, bytesScanned int
	var scanTruncated bool
	err := chunk.ParseOrdered(ctx, chunk.Limits{MaxBytes: b.opts.MaxFileBytes}, workers,
		func(pctx context.Context, emit func(chunk.ParseJob[scanWork]) error) error {
			iter := b.in.Head.Files()
			defer iter.Close()
			return iter.ForEach(func(f *object.File) error {
				if pctx.Err() != nil {
					return pctx.Err()
				}
				if filesScanned >= b.opts.MaxScanFiles || bytesScanned >= b.opts.MaxScanBytes {
					scanTruncated = true
					return storer.ErrStop
				}
				if f.Size > int64(b.opts.MaxFileBytes) || b.ignored(f.Name) {
					return nil
				}
				if _, decls := chunk.Language(f.Name); !decls {
					return nil
				}
				src := b.readFile(f)
				if src == nil {
					return nil
				}
				filesScanned++
				bytesScanned += len(src)
				var hits []hit
				line := 1
				last := 0
				for i := 0; i < len(src); {
					if !wordStart(src[i]) {
						i++
						continue
					}
					j := i + 1
					for j < len(src) && (wordStart(src[j]) || '0' <= src[j] && src[j] <= '9') {
						j++
					}
					if len(wanted[string(src[i:j])]) > 0 {
						line += bytes.Count(src[last:i], []byte{'\n'})
						last = i
						hits = append(hits, hit{string(src[i:j]), line})
					}
					i = j
				}
				if len(hits) == 0 {
					return nil
				}
				return emit(chunk.ParseJob[scanWork]{Path: f.Name, Src: src, Meta: scanWork{hits: hits}})
			})
		},
		func(pf *chunk.File, w *scanWork) {
			if len(pf.Decls) > 0 {
				w.decls = users(pf, w.hits, b.opts.MaxDeclLines)
			}
		},
		func(res chunk.ParseResult[scanWork]) error {
			pf := res.File
			stats.FilesParsed++
			if len(pf.Decls) == 0 {
				return nil
			}
			seenDecl := map[string]bool{}
			for i, decl := range res.Meta.decls {
				h := res.Meta.hits[i]
				if decl == nil {
					continue
				}
				key := h.word + "\x00" + pf.Path + "\x00" + decl.Symbol
				if seenDecl[key] {
					continue
				}
				seenDecl[key] = true
				for _, target := range wanted[h.word] {
					if !target.builder.overlayDecls[pf.Path+"\x00"+decl.Symbol] {
						target.builder.addCandidate(pf, decl, h.line, h.word, target.changed)
					}
				}
			}
			return nil
		},
	)
	stats.FilesScanned += filesScanned
	stats.BytesScanned += bytesScanned
	stats.ScanTruncated = stats.ScanTruncated || scanTruncated
	return err
}

// hit is a wanted word that a file's text holds, and its line.
type hit struct {
	word string
	line int
}

// users is, for each hit, the declaration that uses its word, or nil: the
// smallest one around its line that fits maxLines. A word in the comments
// above a declaration does not use it, as one in a decorator or an
// attribute there does. The declaration around a line depends on the line
// alone, so a line of many hits looks it up once.
func users(pf *chunk.File, hits []hit, maxLines int) []*chunk.Decl {
	decls := make([]*chunk.Decl, len(hits))
	byLine := map[int]*chunk.Decl{}
	var above []int
	for i, h := range hits {
		d, ok := byLine[h.line]
		if !ok {
			d = pf.Enclosing([]int{h.line}, maxLines)
			byLine[h.line] = d
			if d != nil && h.line < d.HeadLine {
				above = append(above, h.line)
			}
		}
		decls[i] = d
	}
	// named holds each identifier on those lines with its line, so a hit is
	// looked up once rather than among all of its line's identifiers.
	named := map[hit]bool{}
	for line, ids := range pf.LineIdentifiers(above) {
		for _, id := range ids {
			named[hit{id, line}] = true
		}
	}
	for i, h := range hits {
		if d := decls[i]; d != nil && h.line < d.HeadLine {
			if looked != nil {
				*looked++
			}
			if !named[h] {
				decls[i] = nil
			}
		}
	}
	return decls
}

// parseWorkers selects how many workers scanParts uses; tests override it to
// compare sequential and parallel runs.
var parseWorkers = chunk.ParseWorkers

// looked, when a test points it at a count, adds up the identifiers that
// users looks at to tell whether a hit's line names its word. Looking among
// all of a line's identifiers for each hit is quadratic in a long line's
// hits, and the count shows that on any machine, where a bound on the
// time users takes holds only on a known one. A test that sets it does not
// run in parallel.
var looked *int
