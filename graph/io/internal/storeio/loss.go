package storeio

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/storeerr"
)

// ErrLossy reports an export into a format, or by a function, that cannot carry a part of
// the graph. The text names what would be lost.
var ErrLossy = errors.New("graph/io: the export would lose a part of the graph")

// CheckLoss returns an error wrapping [ErrLossy] when the snapshot holds what an export of
// node keys, relationships and weights leaves out: labels, node properties, relationship
// types, relationship properties, and, unless isolated is set, nodes without a
// relationship. It names all that there is, so it reads the whole graph, except that it
// stops once every kind was seen.
func (s *Source) CheckLoss(ctx context.Context, isolated bool) (err error) {
	defer func() { err = storeerr.Map(err) }()
	var labels, nodeProps, relTypes, relProps bool
	alone := isolated // seen, or carried and so not looked for
	nodes := s.NodesWithoutKeys(ctx)
	defer nodes.Close()
	for (!labels || !nodeProps || !relTypes || !relProps || !alone) && nodes.Next(ctx) {
		if !labels {
			ids, err := nodes.cur.Labels(s.labelIDs[:0])
			s.labelIDs = ids
			if err != nil {
				return err
			}
			labels = len(ids) > 0
		}
		if !nodeProps {
			if err := nodes.cur.Properties(s.prop); err != nil {
				return err
			}
			if nodeProps = s.prop.Next(); !nodeProps && s.prop.Err() != nil {
				return s.prop.Err()
			}
		}
		if !relTypes || !relProps {
			err := s.OutRelTypes(ctx, nodes.ID(), func(r *Rel) error {
				relTypes = relTypes || r.Type != paged.DefaultRelType
				if relProps {
					return nil
				}
				if err := s.trav.Properties(s.prop); err != nil {
					return err
				}
				relProps = s.prop.Next()
				return s.prop.Err()
			})
			if err != nil {
				return err
			}
		}
		if !alone {
			linked, err := s.HasRels(ctx, nodes.ID())
			if err != nil {
				return err
			}
			alone = !linked
		}
	}
	if err := nodes.Err(); err != nil {
		return err
	}
	var lost []string
	for _, l := range []struct {
		seen bool
		what string
	}{
		{relTypes, "relationship types"}, {relProps, "relationship properties"}, {labels, "node labels"},
		{nodeProps, "node properties"}, {alone && !isolated, "nodes without a relationship"},
	} {
		if l.seen {
			lost = append(lost, l.what)
		}
	}
	if len(lost) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrLossy, strings.Join(lost, ", "))
}
