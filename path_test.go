// SPDX-License-Identifier: MIT

package sunspec

import (
	"context"
	"errors"
	"testing"

	"github.com/otfabric/go-modbus"
	"github.com/otfabric/go-sunspec/registry"
)

func TestParsePointPath(t *testing.T) {
	for _, c := range []struct {
		path  string
		steps []pathStep
		point string
	}{
		{"W", []pathStep{}, "W"},
		{"PFWInj.PF", []pathStep{{"PFWInj", 1, true}}, "PF"},
		{"Crv[2].Pt[13].V", []pathStep{{"Crv", 2, false}, {"Pt", 13, false}}, "V"},
		{"lithium-ion-module[1].V", []pathStep{{"lithium-ion-module", 1, false}}, "V"},
	} {
		steps, point, err := parsePointPath(c.path)
		if err != nil {
			t.Errorf("%s: %v", c.path, err)
			continue
		}
		if point != c.point || len(steps) != len(c.steps) {
			t.Errorf("%s: %v %q, want %v %q", c.path, steps, point, c.steps, c.point)
			continue
		}
		for i := range steps {
			if steps[i] != c.steps[i] {
				t.Errorf("%s: step %d %v, want %v", c.path, i, steps[i], c.steps[i])
			}
		}
	}
	for _, bad := range []string{"", ".", "A.", ".A", "A..B", "A[0].B", "A[01].B", "A[].B", "A[1", "A[1]x.B", "A[x].B",
		"A]1[.B", "A[1].B[2]", "A[99999999999999999999].B", "A[999999].B", "A[[1]].B"} {
		if _, _, err := parsePointPath(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

// curveTarget serves the curve schema with two curves: the first scales its
// point X by its own X_SF, the second has none and none at the top level.
func curveTarget(t *testing.T) (*Device, ModelInstance, *Server) {
	t.Helper()
	v := &Values{}
	v.Add("Crv", (&Values{}).Set("En", "ON").Set("X_SF", -1)).Add("Pt", (&Values{}).Set("X", 1.5).Set("Y", 3))
	v.Add("Crv", (&Values{}).Set("En", "OFF")).Add("Pt", (&Values{}).Set("X", 4).Set("Y", 5))
	v.Add("Fix", (&Values{}).Set("A", 1))
	v.Add("Fix", (&Values{}).Set("A", 2))
	v.Add("Rep", (&Values{}).Set("B", 10))
	srv, err := NewServer(&ServerOptions{BaseAddress: 40000}, ServerModel{Schema: curveSchema(), Values: v})
	if err != nil {
		t.Fatal(err)
	}
	dev, _ := writeTarget(t, srv, modbus.Config{})
	return dev, dev.Discovery.Models[0], srv
}

func TestWritePointPath(t *testing.T) {
	dev, inst, srv := curveTarget(t)
	ctx := testCtx(t)

	for _, c := range []struct {
		path  string
		value any
		raw   any
	}{
		{"Crv[1].En", "OFF", uint16(0)},
		{"Crv[2].En", 1, uint16(1)},
		{"Crv[1].Pt[1].X", 2.5, int16(25)},
		{"Crv[2].Pt[1].X", []uint16{7}, int16(7)},
		{"Crv[1].X_SF", -2, int16(-2)},
		{"Fix[2].A", 9, uint16(9)},
		{"Rep[1].B", 70000, uint32(70000)},
	} {
		p, err := dev.WritePoint(ctx, inst, c.path, c.value)
		if err != nil {
			t.Errorf("WritePoint(%s, %v): %v", c.path, c.value, err)
			continue
		}
		if p.RawValue != c.raw {
			t.Errorf("WritePoint(%s, %v) reads back %v (%T), want %v (%T)", c.path, c.value, p.RawValue, p.RawValue, c.raw, c.raw)
		}
		dm, err := srv.Model(0)
		if err != nil {
			t.Fatal(err)
		}
		if got := dm.PointAt(c.path); got == nil || got.RawValue != c.raw {
			t.Errorf("the device holds %v at %s, want %v", got, c.path, c.raw)
		}
	}
	// The neighbours of what was written are as they were.
	dm, err := srv.Model(0)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]any{"Crv[1].Pt[1].Y": uint16(3), "Crv[2].Pt[1].Y": uint16(5), "Fix[1].A": uint16(1)} {
		if got := dm.PointAt(path); got == nil || got.RawValue != want {
			t.Errorf("%s holds %v, want %v", path, got, want)
		}
	}
	// The scale factor just written scales the next value.
	if p, err := dev.WritePoint(ctx, inst, "Crv[1].Pt[1].X", 2.5); err != nil || p.RawValue != int16(250) {
		t.Errorf("X after X_SF -2: %+v, %v", p, err)
	}
	// ReadPoint takes the same paths.
	if p, err := dev.ReadPoint(ctx, inst, "Crv[2].Pt[1].Y"); err != nil || p.RawValue != uint16(5) {
		t.Errorf("ReadPoint(Crv[2].Pt[1].Y): %+v, %v", p, err)
	}
	if _, err := dev.ReadPoint(ctx, inst, "Crv[3].Pt[1].Y"); !errors.Is(err, ErrPointNotFound) {
		t.Errorf("ReadPoint(Crv[3].Pt[1].Y): %v, want ErrPointNotFound", err)
	}
}

// Every refusal of a path comes before anything is sent.
func TestWritePointPathRefusals(t *testing.T) {
	dev, inst, _ := curveTarget(t)
	sends := 0
	dev.WriteOptions = &WriteOptions{Authorize: func(context.Context, *PointWrite) error {
		sends++
		return nil
	}}
	ctx := testCtx(t)
	for _, c := range []struct {
		path  string
		value any
		want  error
	}{
		{"Crv[1].Pt[1].Y", 1, ErrPointNotWritable},   // read only
		{"Crv[2].Pt[1].X", 1.5, ErrPointNotWritable}, // X_SF not implemented in the curve or above it
		{"Crv.En", 1, ErrPointNotFound},              // a repeating group needs its instance
		{"Crv[3].En", 1, ErrPointNotFound},           // two curves on the device
		{"Fix[3].A", 1, ErrPointNotFound},            // two in the schema
		{"Crv[1].Nope", 1, ErrPointNotFound},
		{"Nope[1].X", 1, ErrPointNotFound},
		{"Crv[1].Pt", 1, ErrPointNotFound}, // a group, not a point
		{"Crv[1].Pt[1]", 1, ErrPointNotFound},
		{"Crv[1].", 1, ErrPointNotFound},
		{"Crv[1].Pt[1].X", "text", ErrEncode},
	} {
		if _, err := dev.WritePoint(ctx, inst, c.path, c.value); !errors.Is(err, c.want) {
			t.Errorf("%s: error %v, want %v", c.path, err, c.want)
		}
	}
	if sends != 0 {
		t.Errorf("%d writes reached Authorize", sends)
	}
}

// A group that occurs once is named with or without its instance; one that
// does not occur once refuses [2].
func TestWritePointPathGroupOnce(t *testing.T) {
	inner := &registry.GroupMeta{Name: "Inner", CountPoint: "N", Length: 1,
		Points: []registry.PointMeta{{Name: "V", Type: "uint16", Size: 1, Offset: 0, Access: "RW"}}}
	outer := &registry.GroupMeta{Name: "Outer", Count: 1, Length: 2, Groups: []*registry.GroupMeta{inner},
		Points: []registry.PointMeta{
			{Name: "O", Type: "int16", Size: 1, Offset: 0, SF: "O_SF", Access: "RW"},
			{Name: "N", Type: "uint16", Size: 1, Offset: 1, Access: "RW"},
		}}
	schema := &registry.ModelMeta{ID: 64033, Name: "m", Group: &registry.GroupMeta{
		Name: "m", Count: 1, Length: 3, Groups: []*registry.GroupMeta{outer},
		Points: append(boundsHeader(), registry.PointMeta{Name: "O_SF", Type: "sunssf", Size: 1, Offset: 2, Access: "R"}),
	}}
	vals := (&Values{}).Set("O_SF", -2)
	vals.Add("Outer", (&Values{}).Set("O", 1.25)).Add("Inner", (&Values{}).Set("V", 3))
	srv, err := NewServer(&ServerOptions{BaseAddress: 40000}, ServerModel{Schema: schema, Values: vals})
	if err != nil {
		t.Fatal(err)
	}
	dev, inst, sh := shimTarget(t, srv, schema)
	ctx := testCtx(t)
	// O is scaled by O_SF of the top-level group, the group that encloses it.
	if p, err := dev.WritePoint(ctx, inst, "Outer.O", 2.5); err != nil || p.RawValue != int16(250) {
		t.Errorf("Outer.O: %+v, %v", p, err)
	}
	if p, err := dev.WritePoint(ctx, inst, "Outer[1].Inner[1].V", 4); err != nil || p.RawValue != uint16(4) {
		t.Errorf("Outer[1].Inner[1].V: %+v, %v", p, err)
	}
	before := sh.writes.Load()
	for path, want := range map[string]error{
		"Outer[2].O":       ErrPointNotFound,    // Outer occurs once
		"Outer.Inner.V":    ErrPointNotFound,    // Inner repeats: its instance is named
		"Outer.N":          ErrPointNotWritable, // counts Inner
		"Outer.Inner[2].V": ErrPointNotFound,    // one Inner on the device
	} {
		if _, err := dev.WritePoint(ctx, inst, path, 1); !errors.Is(err, want) {
			t.Errorf("%s: error %v, want %v", path, err, want)
		}
	}
	if n := sh.writes.Load() - before; n != 0 {
		t.Errorf("%d writes were sent for refused paths", n)
	}
}

// The DER control models of the registry: a power factor in a group that
// occurs once (model 704, scaled by PF_SF of the top-level group) and a point
// of a volt-var curve (model 705).
func TestWritePointPathOfRegistryModels(t *testing.T) {
	ac := (&Values{}).Set("PF_SF", -3).Set("PFWInjEna", "ENABLED")
	ac.Add("PFWInj", (&Values{}).Set("PF", 0.95).Set("Ext", "OVER_EXCITED"))
	ac.Add("PFWInjRvrt", &Values{})
	ac.Add("PFWAbs", &Values{})
	ac.Add("PFWAbsRvrt", &Values{})
	vv := (&Values{}).Set("Ena", "ENABLED").Set("NPt", 2).Set("NCrv", 1).Set("V_SF", -1).Set("DeptRef_SF", 0)
	crv := vv.Add("Crv", (&Values{}).Set("ActPt", 2))
	crv.Add("Pt", (&Values{}).Set("V", 95.0).Set("Var", 10))
	crv.Add("Pt", (&Values{}).Set("V", 105.0).Set("Var", -10))
	srv, err := NewServer(&ServerOptions{BaseAddress: 40000}, ServerModel{ID: 704, Values: ac}, ServerModel{ID: 705, Values: vv})
	if err != nil {
		t.Fatal(err)
	}
	dev, _ := writeTarget(t, srv, modbus.Config{})
	ctx := testCtx(t)
	p, err := dev.WritePoint(ctx, *dev.ModelByID(704), "PFWInj.PF", 0.9)
	if err != nil || p.RawValue != uint16(900) || p.ScaledValue == nil || *p.ScaledValue != 0.9 {
		t.Errorf("704 PFWInj.PF: %+v, %v", p, err)
	}
	if p, err = dev.WritePoint(ctx, *dev.ModelByID(704), "PFWInj.Ext", "UNDER_EXCITED"); err != nil || len(p.Symbols) != 1 || p.Symbols[0] != "UNDER_EXCITED" {
		t.Errorf("704 PFWInj.Ext: %+v, %v", p, err)
	}
	if p, err = dev.WritePoint(ctx, *dev.ModelByID(705), "Crv[1].Pt[2].V", 107.5); err != nil || p.ScaledValue == nil || *p.ScaledValue != 107.5 {
		t.Errorf("705 Crv[1].Pt[2].V: %+v, %v", p, err)
	}
	dm, err := srv.Model(1)
	if err != nil {
		t.Fatal(err)
	}
	if got := dm.PointAt("Crv[1].Pt[1].V"); got == nil || got.ScaledValue == nil || *got.ScaledValue != 95 {
		t.Errorf("705 Crv[1].Pt[1].V changed: %+v", got)
	}
}

func TestPointAt(t *testing.T) {
	_, _, srv := curveTarget(t)
	dm, err := srv.Model(0)
	if err != nil {
		t.Fatal(err)
	}
	if p := dm.PointAt("Crv[1].Pt[1].X"); p == nil || p.ScaledValue == nil || *p.ScaledValue != 1.5 {
		t.Errorf("Crv[1].Pt[1].X: %+v", p)
	}
	if p := dm.PointAt("NCrv"); p == nil || p.RawValue != uint16(2) {
		t.Errorf("NCrv: %+v", p)
	}
	for _, path := range []string{"En", "Crv.En", "Crv[3].En", "Crv[1].Pt[1]", "Crv[", "", "Nope[1].X"} {
		if p := dm.PointAt(path); p != nil {
			t.Errorf("PointAt(%q) = %+v, want nil", path, p)
		}
	}
	var nilModel *DecodedModel
	if nilModel.PointAt("W") != nil {
		t.Error("nil model has a point")
	}
	// Without a schema the path is followed through what was decoded.
	dm.Schema = nil
	if p := dm.PointAt("Crv.En"); p == nil || p.RawValue != uint16(1) {
		t.Errorf("Crv.En without a schema: %+v", p)
	}
}
