// SPDX-License-Identifier: MIT

package sunspec

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/otfabric/go-sunspec/registry"
)

// A point path names one point of a model instance: the groups that enclose
// it, outermost first, each with the number of its instance in brackets
// (counted from 1, as DecodedGroup.Index counts them), then the point's name,
// joined by dots. "PFWInj.PF" is point PF of the group PFWInj, which occurs
// once; "Crv[2].Pt[3].V" is point V of the third Pt of the second Crv. The
// brackets may be left out for a group that occurs once, and only for such a
// group. A name without a dot is a point of the top-level group.

// pathStep is one group of a point path: its name and the instance (from 1).
type pathStep struct {
	group string
	index int
	// bare is true when the path gave no index: the group must occur once.
	bare bool
}

// maxPathIndex bounds an instance number: a model has fewer registers, so no
// group has more instances.
const maxPathIndex = maxModelRegisters

// parsePointPath splits a point path into its groups and its point's name.
func parsePointPath(path string) ([]pathStep, string, error) {
	parts := strings.Split(path, ".")
	steps := make([]pathStep, 0, len(parts)-1)
	for i, part := range parts {
		name, index, bare, err := pathPart(part)
		if err != nil {
			return nil, "", fmt.Errorf("point path %q: %w", path, err)
		}
		if i == len(parts)-1 {
			if !bare {
				return nil, "", fmt.Errorf("point path %q: a point has no instances, %q names one", path, part)
			}
			return steps, name, nil
		}
		steps = append(steps, pathStep{group: name, index: index, bare: bare})
	}
	return steps, "", nil // not reached: strings.Split returns at least one part
}

// pathPart reads one part of a point path: a name, optionally followed by an
// instance number in brackets.
func pathPart(part string) (name string, index int, bare bool, err error) {
	name, rest, hasIndex := strings.Cut(part, "[")
	if name == "" || strings.ContainsAny(name, "]") {
		return "", 0, false, fmt.Errorf("%q is not a name", part)
	}
	if !hasIndex {
		return name, 1, true, nil
	}
	digits, ok := strings.CutSuffix(rest, "]")
	if !ok || digits == "" || digits[0] == '0' || strings.ContainsAny(digits, "[]") {
		return "", 0, false, fmt.Errorf("%q: an instance is a number from 1 in brackets", part)
	}
	n, err := strconv.Atoi(digits)
	if err != nil || n > maxPathIndex {
		return "", 0, false, fmt.Errorf("%q: an instance is a number from 1 to %d in brackets", part, maxPathIndex)
	}
	return name, n, false, nil
}

// schemaAt follows steps through the schema from the top-level group and
// returns the group whose point the path names.
func schemaAt(top *registry.GroupMeta, steps []pathStep, path string, modelID uint16) (*registry.GroupMeta, error) {
	gm := top
	for _, s := range steps {
		child := gm.Group(s.group)
		if child == nil {
			return nil, fmt.Errorf("%w: %s: no group %q in %s of model %d", ErrPointNotFound, path, s.group, groupLabel(gm, top), modelID)
		}
		if s.bare && child.Repeating() {
			return nil, fmt.Errorf("%w: %s: group %s of model %d repeats, name its instance (%s[1])", ErrPointNotFound, path, s.group, modelID, s.group)
		}
		if !child.Repeating() && s.index != 1 {
			return nil, fmt.Errorf("%w: %s: group %s of model %d occurs once", ErrPointNotFound, path, s.group, modelID)
		}
		gm = child
	}
	return gm, nil
}

// groupLabel names a group in an error: "the top-level group" or its name.
func groupLabel(gm, top *registry.GroupMeta) string {
	if gm == top {
		return "the top-level group"
	}
	return "group " + gm.Name
}

// decodedAt follows steps through a decoded model and returns the group
// instance whose point the path names, with the scope of its scale factors
// and count points, or nil when the device does not hold that instance.
func decodedAt(top *DecodedGroup, steps []pathStep) (*DecodedGroup, *scope) {
	if top == nil {
		return nil, nil
	}
	g, sc := top, &scope{group: top}
	for _, s := range steps {
		insts := g.GroupsNamed(s.group)
		if s.index > len(insts) {
			return nil, nil
		}
		g = insts[s.index-1]
		sc = &scope{group: g, parent: sc}
	}
	return g, sc
}

// valuesAt follows steps through v, as DecodedModel.Values returns it, and
// returns the values of the group instance the path names, or nil.
func valuesAt(v *Values, steps []pathStep) *Values {
	for _, s := range steps {
		if v == nil {
			return nil
		}
		insts := v.Groups[s.group]
		if s.index > len(insts) {
			return nil
		}
		v = insts[s.index-1]
	}
	return v
}

// isPath reports whether name is a point path rather than the name of a
// point of the top-level group. Point names of the SunSpec models hold
// neither a dot nor a bracket.
func isPath(name string) bool {
	return strings.ContainsAny(name, ".[")
}

// PointAt returns the point a point path names, or nil when the model does
// not hold it: "W" is a point of the top-level group, "PFWInj.PF" a point of
// a group that occurs once, "Crv[2].Pt[3].V" a point of a repeating group
// (instances counted from 1). Unlike Point, a name without a dot is looked up
// in the top-level group only. Since v0.19.0.
func (m *DecodedModel) PointAt(path string) *DecodedPoint {
	if m == nil {
		return nil
	}
	steps, name, err := parsePointPath(path)
	if err != nil {
		return nil
	}
	if m.Schema != nil && m.Schema.Group != nil {
		if _, err := schemaAt(m.Schema.Group, steps, path, m.ModelID); err != nil {
			return nil
		}
	}
	g, _ := decodedAt(m.Group, steps)
	return g.Point(name)
}
