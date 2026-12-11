//go:build !nsgo_noshader && !nsgo_nokage

package chat

import (
	"testing"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/nsgotest"
)

// TestEffortPrecompiledIRMatchesSource verifies that EffortPicker's precompiled
// shader IR produces the same backend shader output as compiling its Kage source.
func TestEffortPrecompiledIRMatchesSource(t *testing.T) {
	for _, tc := range []struct {
		name   string
		source string
		loaded func() *core.ShaderProgram
	}{
		{"icon", chatEffortIconSource, chatEffortIcon},
		{"panel", chatEffortPanelSource, chatEffortPanel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			compiled, err := core.CompileShader(tc.source)
			if err != nil {
				t.Fatalf("CompileShader: %v", err)
			}
			want, err := nsgotest.TranslateShader(compiled)
			if err != nil {
				t.Fatalf("TranslateShader(compiled): %v", err)
			}
			got, err := nsgotest.TranslateShader(tc.loaded())
			if err != nil {
				t.Fatalf("TranslateShader(loaded): %v", err)
			}
			if got != want {
				t.Fatalf("precompiled IR for %s differs from Kage source; regenerate effort_ir.go with `go tool nsgo shader`", tc.name)
			}
		})
	}
}

// chatEffortShared is what both programs share: the violets, from indigo
// to fuchsia, and a fixed pseudo-random fraction for an index.
const chatEffortShared = `
func hash(i float) float {
	return fract(sin(i*12.9898+78.233) * 43758.5453)
}

func indigo() vec3 { return vec3(0.388, 0.4, 0.945) }
func violet() vec3 { return vec3(0.545, 0.361, 0.965) }
func purple() vec3 { return vec3(0.659, 0.333, 0.969) }
func fuchsia() vec3 { return vec3(0.851, 0.275, 0.937) }

func tone(i float) vec3 {
	m := mod(i, 4)
	if m < 1 {
		return indigo()
	}
	if m < 2 {
		return violet()
	}
	if m < 3 {
		return fuchsia()
	}
	return purple()
}

// cycle samples the violets at f, so a flow repeats seamlessly.
func cycle(f float) vec3 {
	x := fract(f) * 4
	return mix(tone(floor(x)), tone(floor(x)+1), fract(x))
}

func phase(clock, period float) float {
	return mod(clock, period) / period
}

func over(dst vec4, c vec3, a float) vec4 {
	a = clamp(a, 0, 1)
	return vec4(c*a, a) + dst*(1-a)
}
`

// chatEffortIconSource draws behind the trigger's icon: a breathing halo
// in the upper levels, and at the top blocks of data leaving its edge.
const chatEffortIconSource = `package main

var Strength float
var Clock float
var Lively float
` + chatEffortShared + `
func Fragment(dst vec4, pos vec2) vec4 {
	p := pos - rectSize()/2
	s := Strength
	out := vec4(0)
	halo := smoothstep(0.4, 1, s)
	if halo > 0 {
		pulse := 0.6
		if Lively > 0 {
			pulse = 0.5 + 0.5*sin(Clock*1.3)
		}
		r := 7 + 1.5*pulse
		out = over(out, violet(), halo*(0.12+0.18*pulse)*clamp(r-length(p)+0.5, 0, 1))
	}
	top := smoothstep(0.75, 1, s)
	if top > 0 && Lively > 0 {
		for j := range 10 {
			fj := float(j)
			seed := hash(fj + 211)
			period := 1.4 + 1.2*seed
			t := Clock + seed*5
			f := phase(t, period)
			trip := mod(floor(t/period), 1000003)
			angle := 6.28318 * hash(fj*19+trip)
			d := 5 + f*(7+3*seed)
			a := top * smoothstep(0, 0.15, f) * (1 - f) * (0.6 + 0.4*seed)
			size := (1.6 + 1.2*seed) * (1 - 0.4*f)
			center := vec2(d*cos(angle), 0.8*d*sin(angle))
			q := abs(p-center) - size/2
			if max(q.x, q.y) < 0 {
				out = over(out, mix(tone(fj), vec3(1), 0.2), a)
			}
		}
	}
	return out
}
`

// chatEffortPanelSource fills the panel: its wash, aurora, motes and
// turning border, and the bar with its fill and effects, in a coordinate
// from the start of the bar that mirrors right to left. The glow stays
// within the panel's padding.
const chatEffortPanelSource = `package main

var Bar vec4
var Rest vec4
var Fill float
var Strength float
var Clock float
var Lively float
var Rtl float
var Dark float
var Radius float
` + chatEffortShared + `
func box(p, center, half vec2, r float) float {
	q := abs(p-center) - half + r
	return length(max(q, vec2(0))) + min(max(q.x, q.y), 0) - r
}

func panel(pos, size vec2) vec4 {
	out := vec4(0)
	s := Strength
	wash := smoothstep(0.2, 1, s)
	if wash <= 0 {
		return out
	}
	boost := mix(1, 1.5, Dark)
	out = over(out, violet(), clamp((pos.y/size.y-0.25)/0.75, 0, 1)*0.1*wash*boost)
	// Aurora: soft glows wandering slowly, more as the level rises.
	for j := range 3 {
		k := float(j)
		shown := smoothstep(0.45+0.15*k, 1, s)
		if shown <= 0 {
			continue
		}
		at := vec2(0.3+0.2*k, 0.8)
		if Lively > 0 {
			at = vec2(0.5+0.4*sin(Clock*0.23+k*2.1), 0.7+0.25*sin(Clock*0.31+k*1.3))
		}
		d := length(pos - at*size)
		c := violet()
		if j == 1 {
			c = fuchsia()
		} else if j == 2 {
			c = indigo()
		}
		out = over(out, c, 0.16*shown*boost*exp(-d*d/(2*30*30)))
	}
	top := smoothstep(0.75, 1, s)
	if top <= 0 || Lively <= 0 {
		return out
	}
	// Motes float up through the panel and fade.
	for j := range 12 {
		fj := float(j)
		seed := hash(fj + 101)
		period := 5 + 4*seed
		t := Clock + seed*11
		f := phase(t, period)
		trip := mod(floor(t/period), 1000003)
		center := vec2(12+(size.x-24)*hash(fj*7+trip)+6*sin(t*1.1), size.y*(1-f))
		a := top * sin(f*3.14159) * (0.35 + 0.4*seed)
		out = over(out, mix(tone(fj), vec3(1), 0.3), a*clamp(0.8+1.2*seed-length(pos-center)+0.5, 0, 1))
	}
	// The border turns through the violets.
	edge := abs(box(pos, size/2, size/2-0.75, Radius-0.75))
	if edge < 1.5 {
		c := pos - size/2
		angle := atan2(c.x, -c.y)/6.28318 + 0.5
		out = over(out, cycle(angle-phase(Clock, 9)), 0.75*top*clamp(1.25-edge, 0, 1))
	}
	return out
}

func effects(out vec4, u vec2, end, vis float) vec4 {
	s := Strength
	w := Bar.z
	h := Bar.w
	// Blocks of data drift along it at a fixed pace, fading where the fill
	// ends, more of them as the level rises, with trails at the top.
	if s > 0.4 {
		trail := smoothstep(0.8, 1, s)
		loop := w + 24
		for j := range 20 {
			fj := float(j)
			seed := hash(fj)
			shown := clamp((s-0.4-0.5*fj/20)/0.1, 0, 1)
			if shown <= 0 {
				continue
			}
			x := mod(Clock*(18+22*seed)+seed*loop*7, loop) - 12
			lane := 0.5
			if mod(fj, 3) == 0 {
				lane = 0.28
			} else if mod(fj, 3) == 2 {
				lane = 0.72
			}
			for k := range 3 {
				fk := float(k)
				a := shown * 0.65 * vis
				if k > 0 {
					a *= trail * (0.5 - 0.18*fk)
				}
				xk := x - fk*4.8
				a *= clamp(min((xk+3)/9, (end-xk)/9), 0, 1)
				q := abs(u-vec2(xk, h*lane)) - 1.5
				if max(q.x, q.y) < 0 {
					out = over(out, vec3(1), a)
				}
			}
		}
	}
	// A soft highlight sweeps along it, and at the top a second one back.
	band := max(w*0.25, 32)
	sweep := vis * smoothstep(0.1, 0.4, s) * (0.12 + 0.28*s)
	if sweep > 0 {
		d := abs(u.x-(-band+phase(Clock, 4.5)*(w+2*band))) / band
		out = over(out, vec3(1), sweep*clamp(1-d, 0, 1))
	}
	back := vis * smoothstep(0.75, 1, s) * 0.3
	if back > 0 {
		d := abs(u.x-(-band+(1-phase(Clock, 6.5))*(w+2*band))) / band
		out = over(out, vec3(1), back*clamp(1-d, 0, 1))
	}
	// Four-pointed stars twinkle at the top levels, each somewhere new.
	shown := smoothstep(0.75, 1, s) * vis
	if shown > 0 {
		for j := range 6 {
			fj := float(j)
			seed := hash(fj + 17)
			period := 2.4 + 1.6*seed
			t := Clock + seed*7
			glow := sin(phase(t, period) * 3.14159)
			glow *= glow
			trip := mod(floor(t/period), 1000003)
			x := w * hash(fj*31+trip)
			a := shown * glow * clamp((end-x)/12, 0, 1)
			r := (2 + 2.5*seed) * glow
			q := abs(u-vec2(x, 4+(h-8)*hash(fj*47+trip)))
			if a > 0.01 && r > 0 && sqrt(q.x)+sqrt(q.y) < sqrt(r) {
				out = over(out, vec3(1), 0.95*a)
			}
		}
	}
	return out
}

func sparks(out vec4, u vec2, end float) vec4 {
	shown := smoothstep(0.75, 1, Strength)
	if shown <= 0 {
		return out
	}
	for j := range 14 {
		fj := float(j)
		seed := hash(fj + 53)
		period := 2.2 + 1.6*seed
		t := Clock + seed*9
		f := phase(t, period)
		trip := mod(floor(t/period), 1000003)
		x := Bar.z * hash(fj*13+trip)
		a := shown * clamp((end-x)/12, 0, 1) * sin(f*3.14159)
		center := vec2(x+3*sin(t*1.3), 2-f*(10+8*seed))
		r := (0.7 + 0.8*seed) * (1 - 0.4*f)
		out = over(out, mix(tone(fj), vec3(1), 0.45), a*clamp(r-length(u-center)+0.5, 0, 1))
	}
	return out
}

func Fragment(dst vec4, pos vec2) vec4 {
	out := panel(pos, rectSize())
	s := Strength
	w := Bar.z
	h := Bar.w
	r := h / 2
	u := pos - Bar.xy
	if Rtl > 0 {
		u.x = w - u.x
	}
	end := w * clamp(Fill, 0, 1)
	// The fill is one pill from the start; shorter than its own cap it
	// keeps the cap's shape and fades.
	vis := clamp(end/(2*r), 0, 1)
	fillEnd := max(end, 2*r)
	body := box(u, vec2(fillEnd/2, r), vec2(fillEnd/2, r), r)
	flow := 0.0
	if Lively > 0 {
		flow = phase(Clock, 16)
	}
	top := smoothstep(0.75, 1, s)
	glow := smoothstep(0.45, 1, s) * vis
	if glow > 0 && body > 0 {
		pulse := 0.8
		if Lively > 0 {
			pulse = 0.7 + 0.3*sin(Clock*1.4)
		}
		out = over(out, violet(), 0.55*glow*pulse*exp(-body*body/(2*4*4)))
		if top > 0 {
			out = over(out, cycle(0.5-flow), 0.45*top*pulse*vis*exp(-body*body/(2*6*6)))
		}
	}
	track := box(u, vec2(w/2, r), vec2(w/2, r), r)
	out = over(out, Rest.rgb/max(Rest.a, 0.001), Rest.a*clamp(0.5-track, 0, 1))
	if vis > 0 {
		f := clamp(u.x/fillEnd, 0, 1)
		c := mix(mix(indigo(), violet(), 0.25), mix(violet(), fuchsia(), 0.6*s), f)
		if top > 0 {
			c = mix(c, cycle(f-flow), top)
		}
		inside := clamp(0.5-body, 0, 1)
		if inside > 0 {
			fill := over(vec4(0), c, vis)
			if u.y < r {
				// A gloss across the top gives it depth.
				fill = over(fill, vec3(1), 0.22*vis*(1-u.y/r))
			}
			if Lively > 0 {
				fill = effects(fill, u, end, vis)
			}
			out = fill*inside + out*(1-fill.a*inside)
		}
	}
	if Lively > 0 {
		out = sparks(out, u, end)
	}
	return out
}
`
