//go:build js && wasm

package miniprogram

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"strings"
	"syscall/js"
	"testing"
	"time"
)

// standInFiles is a FileSystemManager over files, answering readFile asynchronously as hosts do; fail answers every read with that result instead, and failOn answers reads of its paths with theirs.
type standInFiles struct {
	files  map[string][]byte
	fail   map[string]any
	failOn map[string]map[string]any
	// asked are the paths read, in order, and opts their options.
	asked []string
	opts  []js.Value
	funcs []js.Func
}

func (f *standInFiles) api(t *testing.T) js.Value {
	t.Helper()
	readFile := js.FuncOf(func(_ js.Value, args []js.Value) any {
		o := args[0]
		name := o.Get("filePath").String()
		f.asked = append(f.asked, name)
		f.opts = append(f.opts, o)
		var answer func()
		if res, ok := f.failOn[name]; ok {
			answer = func() { o.Call("fail", res) }
		} else if data, ok := f.files[name]; ok && f.fail == nil {
			buf := js.Global().Get("Uint8Array").New(len(data))
			js.CopyBytesToJS(buf, data)
			answer = func() { o.Call("success", map[string]any{"data": buf.Get("buffer")}) }
		} else {
			res := f.fail
			if res == nil {
				res = map[string]any{"errMsg": "readFile:fail no such file or directory, open " + name}
			}
			answer = func() { o.Call("fail", res) }
		}
		var later js.Func
		later = js.FuncOf(func(js.Value, []js.Value) any { later.Release(); answer(); return nil })
		js.Global().Call("setTimeout", later, 0)
		return nil
	})
	fsm := js.Global().Get("Object").New()
	fsm.Set("readFile", readFile)
	getFSM := js.FuncOf(func(js.Value, []js.Value) any { return fsm })
	f.funcs = append(f.funcs, readFile, getFSM)
	t.Cleanup(func() {
		for _, fn := range f.funcs {
			fn.Release()
		}
	})
	api := js.Global().Get("Object").New()
	api.Set("getFileSystemManager", getFSM)
	return api
}

func TestAssetReaderReadsPackageResources(t *testing.T) {
	files := &standInFiles{files: map[string][]byte{
		"/resources/data/x.yaml":      []byte("hp: 3\n"),
		"resources/only-relative.bin": {0, 1, 2, 255},
	}}
	r := newAssetReader(files.api(t), packageResourceRoots...)
	data, err := r.read(context.Background(), "data/x.yaml")
	if err != nil || string(data) != "hp: 3\n" {
		t.Fatalf("read = %q, %v", data, err)
	}
	if !slices.Equal(files.asked, []string{"/resources/data/x.yaml"}) {
		t.Errorf("asked %q, want the absolute resources path alone", files.asked)
	}
	if enc := files.opts[0].Get("encoding"); !enc.IsUndefined() {
		t.Errorf("readFile got encoding %v, want none so the data is an ArrayBuffer", enc)
	}
	files.asked = nil
	data, err = r.read(context.Background(), "only-relative.bin")
	if err != nil || !slices.Equal(data, []byte{0, 1, 2, 255}) {
		t.Fatalf("read = %v, %v", data, err)
	}
	if !slices.Equal(files.asked, []string{"/resources/only-relative.bin", "resources/only-relative.bin"}) {
		t.Errorf("asked %q", files.asked)
	}
}

func TestAssetReaderMoreRoots(t *testing.T) {
	files := &standInFiles{files: map[string][]byte{
		"/subpackages/level1/resources/level1/map.tmx": []byte("<map/>"),
	}}
	r := newAssetReader(files.api(t), "/resources/", "/subpackages/level1/resources/")
	data, err := r.read(context.Background(), "level1/map.tmx")
	if err != nil || string(data) != "<map/>" {
		t.Fatalf("read = %q, %v", data, err)
	}
}

// TestAssetReaderLocates checks a reader with locate, as a mini game's: it reads a path from the roots locate gives once it has loaded what holds the path, and answers locate's error, a subpackage that did not load, without reading.
func TestAssetReaderLocates(t *testing.T) {
	files := &standInFiles{files: map[string][]byte{
		"subpackages/level1/resources/level1/map.tmx": []byte("<map/>"),
	}}
	failed := errors.New("subpackage level1 did not load")
	var located []string
	r := &assetReader{api: files.api(t), locate: func(_ context.Context, p string) ([]string, error) {
		located = append(located, p)
		if p == "level2/map.tmx" {
			return nil, failed
		}
		return []string{"/subpackages/level1/resources/", "subpackages/level1/resources/"}, nil
	}}
	data, err := r.read(context.Background(), "level1/map.tmx")
	if err != nil || string(data) != "<map/>" {
		t.Fatalf("read = %q, %v", data, err)
	}
	files.asked = nil
	if _, err := r.read(context.Background(), "level2/map.tmx"); !errors.Is(err, failed) {
		t.Fatalf("read of an asset whose subpackage failed = %v", err)
	}
	if len(files.asked) != 0 || !slices.Equal(located, []string{"level1/map.tmx", "level2/map.tmx"}) {
		t.Errorf("asked %q, located %q", files.asked, located)
	}
}

func TestAssetReaderMissingIsNotExist(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail map[string]any
	}{
		{"message", nil},
		{"errno", map[string]any{"errMsg": "readFile:fail", "errno": readFileErrnoNotFound}},
		{"alipay", map[string]any{"errMsg": "文件不存在 file not exist"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := &standInFiles{fail: tc.fail}
			r := newAssetReader(files.api(t), packageResourceRoots...)
			_, err := r.read(context.Background(), "missing.png")
			if !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("err = %v, want fs.ErrNotExist", err)
			}
			if len(files.asked) != len(packageResourceRoots) {
				t.Errorf("asked %q, want every root", files.asked)
			}
		})
	}
}

func TestAssetReaderOtherFailureTriesNextRoot(t *testing.T) {
	files := &standInFiles{
		files:  map[string][]byte{"resources/a.bin": []byte("a")},
		failOn: map[string]map[string]any{"/resources/a.bin": {"errMsg": "readFile:fail invalid path"}},
	}
	r := newAssetReader(files.api(t), packageResourceRoots...)
	data, err := r.read(context.Background(), "a.bin")
	if err != nil || string(data) != "a" {
		t.Fatalf("read = %q, %v, want the second root's file", data, err)
	}
	if !slices.Equal(files.asked, []string{"/resources/a.bin", "resources/a.bin"}) {
		t.Errorf("asked %q", files.asked)
	}
}

func TestAssetReaderOtherFailureWinsOverNotFound(t *testing.T) {
	for _, tc := range []struct {
		name   string
		failOn map[string]map[string]any
		fail   map[string]any
		path   string
	}{
		{"first root", map[string]map[string]any{"/resources/secret.bin": {"errMsg": "readFile:fail permission denied"}}, nil, "/resources/secret.bin"},
		{"second root", map[string]map[string]any{"resources/secret.bin": {"errMsg": "readFile:fail permission denied"}}, nil, "resources/secret.bin"},
		{"every root", nil, map[string]any{"errMsg": "readFile:fail permission denied"}, "/resources/secret.bin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := &standInFiles{fail: tc.fail, failOn: tc.failOn}
			r := newAssetReader(files.api(t), packageResourceRoots...)
			_, err := r.read(context.Background(), "secret.bin")
			if err == nil || errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("err = %v, want a failure other than not-exist", err)
			}
			if pe, ok := errors.AsType[*fs.PathError](err); !ok || pe.Path != tc.path || pe.Err.Error() != "readFile:fail permission denied" {
				t.Errorf("err = %#v", err)
			}
			if len(files.asked) != len(packageResourceRoots) {
				t.Errorf("asked %q, want every root", files.asked)
			}
		})
	}
}

// throwing is a JS function that throws msg, as a host API rejecting its arguments does.
func throwing(msg string) js.Value {
	return js.Global().Get("Function").New("throw new Error(" + js.Global().Get("JSON").Call("stringify", msg).String() + ")")
}

func TestAssetReaderHostThrows(t *testing.T) {
	t.Run("getFileSystemManager", func(t *testing.T) {
		api := js.Global().Get("Object").New()
		api.Set("getFileSystemManager", throwing("no file system"))
		_, err := newAssetReader(api, packageResourceRoots...).read(context.Background(), "a")
		var pe *fs.PathError
		if !errors.As(err, &pe) || pe.Path != "/resources/a" || !strings.Contains(err.Error(), "no file system") {
			t.Fatalf("err = %v, want a PathError carrying the thrown message", err)
		}
	})
	t.Run("readFile", func(t *testing.T) {
		fsm := js.Global().Get("Object").New()
		fsm.Set("readFile", throwing("bad filePath"))
		getFSM := js.FuncOf(func(js.Value, []js.Value) any { return fsm })
		defer getFSM.Release()
		api := js.Global().Get("Object").New()
		api.Set("getFileSystemManager", getFSM)
		_, err := newAssetReader(api, packageResourceRoots...).read(context.Background(), "a")
		if err == nil || errors.Is(err, fs.ErrNotExist) || !strings.Contains(err.Error(), "bad filePath") {
			t.Fatalf("err = %v, want the thrown message", err)
		}
	})
	t.Run("missing getFileSystemManager", func(t *testing.T) {
		_, err := newAssetReader(js.Global().Get("Object").New(), packageResourceRoots...).read(context.Background(), "a")
		if !errors.Is(err, errors.ErrUnsupported) {
			t.Fatalf("err = %v, want errors.ErrUnsupported", err)
		}
	})
}

func TestAssetReaderCancelled(t *testing.T) {
	files := &standInFiles{files: map[string][]byte{"/resources/a": []byte("a")}}
	r := newAssetReader(files.api(t), packageResourceRoots...)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.read(ctx, "a"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	// The host's late answer lands in the buffered channel without blocking.
	time.Sleep(10 * time.Millisecond)
}

func TestAssetReaderWithoutReadFile(t *testing.T) {
	api := js.Global().Get("Object").New()
	getFSM := js.FuncOf(func(js.Value, []js.Value) any { return js.Global().Get("Object").New() })
	defer getFSM.Release()
	api.Set("getFileSystemManager", getFSM)
	_, err := newAssetReader(api, packageResourceRoots...).read(context.Background(), "a")
	if !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("err = %v, want errors.ErrUnsupported", err)
	}
}
