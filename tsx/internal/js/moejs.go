//go:build !js

package js

import (
	"encoding/base64"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"
	"weak"

	_ "github.com/MoeForge/moejs" // registers the compiler with the engine
	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/compiler"
	"github.com/MoeForge/moejs/engine"
	"github.com/MoeForge/moejs/syntax"
	"github.com/go-sourcemap/sourcemap"
)

var engineProperties = EngineProperties{CanInterrupt: true}

// Program is a script compiled for RunProgram.
type Program struct {
	name string
	code *bytecode.Function
	sm   *sourcemap.Consumer
}

// MustCompile compiles src, as strict mode code when strict is set.
func MustCompile(name, src string, strict bool) *Program {
	if strict && !strings.HasPrefix(strings.TrimSpace(src), `"use strict"`) {
		src = `"use strict";` + src
	}
	p, err := compile(name, src)
	if err != nil {
		panic(err)
	}
	return p
}

func compile(name, src string) (*Program, error) {
	s, err := syntax.ParseScript(name, src, syntax.Options{})
	if err != nil {
		return nil, err
	}
	code, err := compiler.CompileScript(s)
	if err != nil {
		return nil, err
	}
	return &Program{name: name, code: code, sm: inlineSourceMap(name, src)}, nil
}

const inlineMap = "//# sourceMappingURL=data:application/json;base64,"

// inlineSourceMap reads the source map a script carries inline, as esbuild
// writes it, nil when it carries none.
func inlineSourceMap(name, src string) *sourcemap.Consumer {
	i := strings.LastIndex(src, inlineMap)
	if i < 0 {
		return nil
	}
	data, _, _ := strings.Cut(src[i+len(inlineMap):], "\n")
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(data))
	if err != nil {
		return nil
	}
	sm, err := sourcemap.Parse(name, b)
	if err != nil {
		return nil
	}
	return sm
}

// Runtime is a JavaScript realm backed by moejs.
type Runtime struct {
	realm   *engine.Realm
	mapper  FieldNameMapper
	tracker AsyncContextTracker
	// depth counts the calls from Go into JS under way: the outermost one
	// runs the promise jobs the calls queued as it returns.
	depth  int
	protos map[reflect.Type]*engine.Object
	// maps are the source maps of the scripts run, by name, which stacks
	// are read through.
	maps map[string]*sourcemap.Consumer
	// onMemoryLimit gives the error a call stopped at the memory limit
	// fails with (SetMemoryLimit).
	onMemoryLimit func() error
	// held are the objects Go holds, weakly, which the memory limit's
	// measurements count as kept while Go keeps them: what Go holds of
	// the realm, a handler or a promise it settles later, no JS object
	// leads to. compacted is how many were held at the last compaction.
	held      []weak.Pointer[Object]
	compacted int
}

func New() *Runtime {
	return &Runtime{
		realm:  engine.NewRealmWith(engine.RealmOptions{}),
		mapper: uncapMapper{},
		protos: map[reflect.Type]*engine.Object{},
		maps:   map[string]*sourcemap.Consumer{},
	}
}

// enter runs f as a call from Go into JS. The outermost call runs the
// promise jobs as it returns, with tracking paused through
// the async context tracker. A Go panic unwinds the JS frames and goes
// on in the Go code that called JS, which finds the realm usable.
func (r *Runtime) enter(f func() error) (err error) {
	realm := r.realm
	saved := realm.CallState()
	outer := r.depth == 0
	if outer {
		realm.HoldJobs()
	}
	r.depth++
	done := false
	defer func() {
		r.depth--
		if !done {
			realm.RestoreCallState(saved)
			if outer {
				realm.DropJobs(errPanicked)
			}
		}
	}()
	err = f()
	if outer {
		err = r.release(err)
		if r.onMemoryLimit != nil && realm.StartRebase() {
			// The budget bounds what the realm keeps between calls, not
			// what it allocated since it started.
			_ = realm.RebaseAllocation(func(func(engine.Value)) {})
		}
	}
	done = true
	return r.wrapError(err)
}

var errPanicked = errors.New("js: a Go panic unwound the call")

func (r *Runtime) release(err error) error {
	if t := r.tracker; t != nil && r.realm.JobsPending() {
		t.Resumed(t.Grab())
		defer t.Exited()
	}
	return r.realm.ReleaseJobs(err)
}

// value runs f as a call into JS, returning what it returns.
func (r *Runtime) value(f func() (engine.Value, error)) (Value, error) {
	var v engine.Value
	err := r.enter(func() (err error) {
		v, err = f()
		return err
	})
	if err != nil {
		return nil, err
	}
	return r.wrap(v), nil
}

// must runs f as a call into JS, panicking with what it throws, as the
// methods reading an object do.
func (r *Runtime) must(f func() (engine.Value, error)) engine.Value {
	var v engine.Value
	if err := r.enter(func() (err error) {
		v, err = f()
		return err
	}); err != nil {
		panic(err)
	}
	return v
}

func (r *Runtime) RunProgram(p *Program) (Value, error) {
	if p.sm != nil {
		r.maps[p.name] = p.sm
	} else if _, known := r.maps[p.name]; !known {
		r.maps[p.name] = nil
	}
	return r.value(func() (engine.Value, error) { return r.realm.RunScript(p.code) })
}

func (r *Runtime) RunScript(name, source string) (Value, error) {
	p, err := compile(name, source)
	if err != nil {
		return nil, err
	}
	return r.RunProgram(p)
}

func (r *Runtime) RunString(source string) (Value, error) { return r.RunScript("<eval>", source) }

func (r *Runtime) GlobalObject() *Object { return r.object(r.realm.Global) }

func (r *Runtime) Get(name string) Value { return r.GlobalObject().Get(name) }

func (r *Runtime) Set(name string, value any) error { return r.GlobalObject().Set(name, value) }

func (r *Runtime) NewObject() *Object { return r.object(r.realm.NewObject()) }

func (r *Runtime) NewArray(items ...any) *Object {
	values := make([]engine.Value, len(items))
	for i, item := range items {
		values[i] = raw(r.ToValue(item))
	}
	return r.object(r.realm.NewArrayFromSlice(values))
}

func (r *Runtime) NewArrayBuffer(data []byte) ArrayBuffer {
	o, err := r.realm.NewArrayBuffer(data)
	if err != nil {
		panic(r.wrapError(err))
	}
	return ArrayBuffer{o: o}
}

func (r *Runtime) NewPromise() (*Promise, func(any) error, func(any) error) {
	p, resolve, reject := r.realm.NewPromiseWithResolvers()
	settle := func(fn *engine.Object) func(any) error {
		// The function's wrapper keeps what waits on the promise counted.
		f := r.object(fn)
		return func(v any) error {
			arg := raw(r.ToValue(v))
			return r.enter(func() error {
				_, err := r.realm.CallObject(f.o, engine.Undefined(), []engine.Value{arg})
				return err
			})
		}
	}
	return &Promise{r: r, o: p}, settle(resolve), settle(reject)
}

func (r *Runtime) NewTypeError(format string, args ...any) *Object {
	return r.object(r.realm.NewError(engine.KindTypeError, format, args...))
}

// NewGoError makes an Error of err, which an exception carrying it unwraps
// to.
func (r *Runtime) NewGoError(err error) *Object {
	v, ok := r.realm.ThrownValue(err)
	if !ok || !v.IsObject() {
		return r.object(r.realm.NewError(engine.KindError, "%s", err.Error()))
	}
	return r.object(v.AsObject())
}

func (r *Runtime) New(constructor Value, args ...Value) (*Object, error) {
	in := raws(args)
	v, err := r.value(func() (engine.Value, error) { return r.realm.Construct(raw(constructor), in, nil) })
	if err != nil {
		return nil, err
	}
	o, _ := v.(*Object)
	return o, nil
}

// ToObject boxes v using the realm's prototypes and returns objects unchanged.
func (r *Runtime) ToObject(v Value) *Object {
	if o, ok := v.(*Object); ok {
		return o
	}
	o, err := r.realm.ToObject(raw(v))
	if err != nil {
		panic(r.wrapError(err))
	}
	return r.object(o)
}

func (r *Runtime) ExportTo(v Value, target any) error {
	switch out := target.(type) {
	case *Value:
		*out = v
		return nil
	case **Object:
		*out = nil
		if v != nil && !IsUndefined(v) && !IsNull(v) {
			*out = r.ToObject(v)
		}
		return nil
	}
	t := reflect.ValueOf(target)
	if t.Kind() != reflect.Pointer || t.IsNil() {
		return errors.New("js: ExportTo needs a non-nil pointer")
	}
	out, err := r.exportAs(v, t.Elem().Type())
	if err != nil {
		return err
	}
	t.Elem().Set(out)
	return nil
}

type uncapMapper struct{}

func (uncapMapper) FieldName(_ reflect.Type, f reflect.StructField) string { return uncap(f.Name) }
func (uncapMapper) MethodName(_ reflect.Type, m reflect.Method) string     { return uncap(m.Name) }

func uncap(s string) string {
	if s == "" {
		return s
	}
	return strings.ToLower(s[:1]) + s[1:]
}

// UncapFieldNameMapper lowercases the first letter of Go fields and methods.
func UncapFieldNameMapper() FieldNameMapper { return uncapMapper{} }

func (r *Runtime) SetFieldNameMapper(mapper FieldNameMapper) { r.mapper = mapper }
func (r *Runtime) SetTimeSource(now func() time.Time)        { r.realm.SetNow(now) }

func (r *Runtime) SetAsyncContextTracker(tracker AsyncContextTracker) { r.tracker = tracker }

// SetPromiseJobFilter does nothing: moejs drops the queued jobs when it
// interrupts a call.
func (r *Runtime) SetPromiseJobFilter(func(any) bool) {}

// DrainPromiseJobs has nothing to run: the outermost call runs the jobs.
func (r *Runtime) DrainPromiseJobs() error { return nil }

func (r *Runtime) Interrupt(value any) { r.realm.Interrupt(value) }
func (r *Runtime) ClearInterrupt()     { r.realm.ClearInterrupt() }

// Close lets go of what the realm keeps of finished calls.
func (r *Runtime) Close() { r.realm.ReleaseCallData() }

// SetMemoryLimit stops the realm's calls once its JavaScript keeps and
// allocates more than limit bytes beyond what the realm keeps now: they
// fail with an *InterruptedError of what onLimit returns. A limit of zero
// or less removes it.
func SetMemoryLimit(r *Runtime, limit int64, onLimit func() error) {
	if r.onMemoryLimit == nil {
		r.realm.AddLiveRoots(r.liveRoots)
	}
	r.onMemoryLimit = onLimit
	if limit <= 0 {
		r.realm.SetMemoryLimit(0)
		return
	}
	// What the realm keeps already, its globals and the host's APIs,
	// comes on top of what its code may keep.
	r.realm.SetMemoryLimit(limit + r.realm.MeasureLive(r.liveRoots))
}

// hold counts o as kept while Go keeps it, once a memory limit is set.
func (r *Runtime) hold(o *Object) {
	if r.onMemoryLimit == nil {
		return
	}
	r.held = append(r.held, weak.Make(o))
	if len(r.held) >= 2*r.compacted+1024 {
		r.compact()
	}
}

// compact drops what Go no longer holds.
func (r *Runtime) compact() {
	kept := r.held[:0]
	for _, w := range r.held {
		if w.Value() != nil {
			kept = append(kept, w)
		}
	}
	clear(r.held[len(kept):])
	r.held = kept
	r.compacted = len(kept)
}

func (r *Runtime) liveRoots(add func(engine.Value)) {
	r.compact()
	for _, w := range r.held {
		if o := w.Value(); o != nil {
			add(engine.ObjectValue(o.o))
		}
	}
}

// TrackCallers does nothing: the engine captures the current call stack.
func TrackCallers(*Runtime) {}

// position is a script's position in a stack.
var position = regexp.MustCompile(`([^\s()]+):(\d+):(\d+)`)

// Caller is the line of JS code r runs now, through the source maps the code carries, as file and line; ok is false while r runs none.
func Caller(r *Runtime) (file string, line int, ok bool) {
	if r.depth == 0 {
		return "", 0, false
	}
	stack := r.realm.StackTrace(engine.ObjectValue(r.realm.NewError(engine.KindError, "")))
	for frame := range strings.SplitSeq(stack, "\n") {
		m := position.FindStringSubmatch(frame)
		if m == nil {
			continue
		}
		if _, known := r.maps[m[1]]; known {
			file, line, _ := r.sourcePosition(m)
			return file, line, true
		}
	}
	return "", 0, false
}

// mapStack writes the positions of a stack in scripts with source maps
// as their sources'.
func (r *Runtime) mapStack(stack string) string {
	if len(r.maps) == 0 {
		return stack
	}
	return position.ReplaceAllStringFunc(stack, func(at string) string {
		file, line, column := r.sourcePosition(position.FindStringSubmatch(at))
		return fmt.Sprintf("%s:%d:%d", file, line, column)
	})
}

// sourcePosition takes the captures from position and resolves their
// source map when one covers the frame.
func (r *Runtime) sourcePosition(frame []string) (file string, line, column int) {
	file = frame[1]
	line, _ = strconv.Atoi(frame[2])
	column, _ = strconv.Atoi(frame[3])
	if sm := r.maps[file]; sm != nil {
		if src, _, l, c, ok := sm.Source(line, column-1); ok {
			return src, l, c + 1
		}
	}
	return file, line, column
}

// Exception is what JS threw, with its stack read through the scripts'
// source maps.
type Exception struct {
	r   *Runtime
	err *engine.Exception
}

func (e *Exception) Value() Value { return e.r.wrap(e.err.Value) }

func (e *Exception) Error() string {
	if s := e.stack(); s != "" {
		return s
	}
	return e.Value().String()
}

func (e *Exception) stack() string {
	s := e.err.Stack
	if s == "" {
		s = e.r.realm.StackTrace(e.err.Value)
	}
	return e.r.mapStack(s)
}

func (e *Exception) String() string { return e.Error() }

// Unwrap is the Go error a host function failed with, which the
// exception carries.
func (e *Exception) Unwrap() error { return e.err.Unwrap() }

// InterruptedError stops a call the host interrupted.
type InterruptedError struct{ err *engine.InterruptedError }

func (e *InterruptedError) Error() string  { return e.err.Error() }
func (e *InterruptedError) String() string { return e.err.Error() }
func (e *InterruptedError) Unwrap() error  { return e.err.Unwrap() }

// Value is what the host interrupted the call with.
func (e *InterruptedError) Value() any { return e.err.Value }

// CallError is nil: moejs drops the jobs an interrupt cut, the calls' among
// them.
func (*InterruptedError) CallError() error { return nil }

// StackOverflowError is kept for the shared API: moejs throws a RangeError
// past its call depth, which JS can catch.
type StackOverflowError struct{ msg string }

func (e *StackOverflowError) Error() string  { return e.msg }
func (e *StackOverflowError) String() string { return e.msg }
func (*StackOverflowError) Unwrap() error    { return nil }

func (r *Runtime) wrapError(err error) error {
	switch e := err.(type) {
	case nil:
		return nil
	case *engine.Exception:
		return &Exception{r: r, err: e}
	case *engine.InterruptedError:
		if _, ok := e.Value.(*engine.MemoryLimitError); ok && r.onMemoryLimit != nil {
			if cause := r.onMemoryLimit(); cause != nil {
				e = &engine.InterruptedError{Value: cause}
			}
		}
		return &InterruptedError{err: e}
	}
	return err
}

// thrown is the error a Go function failing with p, what it panicked
// with, returns to JS; ok is false for a Go panic, which goes on.
func (r *Runtime) thrown(p any) (error, bool) {
	switch v := p.(type) {
	case *Exception:
		return v.err, true
	case *InterruptedError:
		return v.err, true
	case *engine.Exception:
		return v, true
	case *engine.InterruptedError:
		return v, true
	case Value:
		return r.realm.Throw(raw(v)), true
	}
	return nil, false
}

// native makes a host function of fn, which throws what fn panics with
// when it is a JS value or exception.
func (r *Runtime) native(fn func(FunctionCall) Value) engine.NativeFunc {
	return func(_ *engine.Realm, this engine.Value, args []engine.Value) (res engine.Value, err error) {
		defer func() {
			if p := recover(); p != nil {
				e, ok := r.thrown(p)
				if !ok {
					panic(p)
				}
				res, err = engine.Undefined(), e
			}
		}()
		v := fn(FunctionCall{This: r.wrap(this), Arguments: r.wrapAll(args)})
		return raw(v), nil
	}
}

func (r *Runtime) function(name string, fn func(FunctionCall) Value) *Object {
	return r.object(r.realm.NewHostFunction(engine.FromGoString(name), 0, r.native(fn)))
}

func (r *Runtime) constructor(fn func(ConstructorCall) *Object) *Object {
	ctor := func(_ *engine.Realm, args []engine.Value, newTarget *engine.Object) (res engine.Value, err error) {
		defer func() {
			if p := recover(); p != nil {
				e, ok := r.thrown(p)
				if !ok {
					panic(p)
				}
				res, err = engine.Undefined(), e
			}
		}()
		this, err := r.realm.OrdinaryCreateFromConstructor(newTarget, r.realm.ObjectPrototype, engine.ClassObject)
		if err != nil {
			return engine.Undefined(), err
		}
		o := fn(ConstructorCall{This: r.object(this), Arguments: r.wrapAll(args), NewTarget: r.object(newTarget)})
		if o == nil {
			return engine.ObjectValue(this), nil
		}
		return engine.ObjectValue(o.o), nil
	}
	c := r.realm.NewNativeConstructor(engine.EmptyString(), 0, nil, ctor)
	proto := r.realm.NewObject()
	var d engine.PropertyDescriptor
	d.SetValue(engine.ObjectValue(c))
	d.SetWritable(true)
	d.SetConfigurable(true)
	d.SetEnumerable(false)
	proto.DefineOwnProperty(r.realm, r.realm.KeyFromGoString("constructor"), d)
	d = engine.PropertyDescriptor{}
	d.SetValue(engine.ObjectValue(proto))
	d.SetWritable(true)
	d.SetConfigurable(false)
	d.SetEnumerable(false)
	c.DefineOwnProperty(r.realm, r.realm.KeyFromGoString("prototype"), d)
	return r.object(c)
}

// AssertFunction returns v as a function Go calls.
func AssertFunction(v Value) (Callable, bool) {
	o, ok := v.(*Object)
	if !ok || !o.o.IsCallable() {
		return nil, false
	}
	r := o.r
	return func(this Value, args ...Value) (Value, error) {
		t, in := raw(this), raws(args)
		return r.value(func() (engine.Value, error) { return r.realm.CallObject(o.o, t, in) })
	}, true
}

// AssertConstructor returns v as a constructor Go calls with new.
func AssertConstructor(v Value) (Constructor, bool) {
	o, ok := v.(*Object)
	if !ok || !engine.IsConstructor(engine.ObjectValue(o.o)) {
		return nil, false
	}
	r := o.r
	return func(newTarget *Object, args ...Value) (*Object, error) {
		var target *engine.Object
		if newTarget != nil {
			target = newTarget.o
		}
		in := raws(args)
		res, err := r.value(func() (engine.Value, error) {
			return r.realm.Construct(engine.ObjectValue(o.o), in, target)
		})
		if err != nil {
			return nil, err
		}
		obj, _ := res.(*Object)
		return obj, nil
	}, true
}
