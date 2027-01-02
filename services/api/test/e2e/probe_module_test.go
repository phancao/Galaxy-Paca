package e2e_test

// probeModule assembles a plugin that, every time the host calls it, makes the
// same list of host calls and stores each answer in its key-value store under
// "<entry point>/<step key>". The Go fixture cannot do this: the host's core
// functions return two values, which Go cannot import.

type probeStep struct {
	key  string
	fn   string
	args []string
}

const (
	wasmI32 = 0x7f
	wasmI64 = 0x7e
)

// Function types of the module, by index.
const (
	typeRead     = iota // (ptr, len) -> (ptr, len)
	typeRecord          // (ptr, len) -> ok
	typeTwoTexts        // (ptr, len, ptr, len) -> ok
	typeRequest         // (ptr, len) -> packed answer
	typeEvent           // (topicPtr, topicLen, ptr, len)
	typeMalloc          // (size) -> ptr
	typePlain           // ()
)

var probeTypes = [][2][]byte{
	typeRead:     {{wasmI64, wasmI64}, {wasmI64, wasmI64}},
	typeRecord:   {{wasmI64, wasmI64}, {wasmI32}},
	typeTwoTexts: {{wasmI64, wasmI64, wasmI64, wasmI64}, {wasmI32}},
	typeRequest:  {{wasmI32, wasmI32}, {wasmI64}},
	typeEvent:    {{wasmI32, wasmI32, wasmI32, wasmI32}, nil},
	typeMalloc:   {{wasmI32}, {wasmI32}},
	typePlain:    {nil, nil},
}

// probeImports are the host functions a step may name. storage_set is last.
var probeImports = []struct {
	name string
	typ  int
}{
	{"tasks_list", typeRead}, {"task_get", typeRead}, {"project_get", typeRead}, {"members_list", typeRead},
	{"activity_record", typeRecord}, {"event_emit", typeTwoTexts}, {"storage_set", typeTwoTexts},
}

func uleb(v uint64) []byte {
	var out []byte
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v == 0 {
			return append(out, b)
		}
		out = append(out, b|0x80)
	}
}

func sleb(v int64) []byte {
	var out []byte
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0) {
			return append(out, b)
		}
		out = append(out, b|0x80)
	}
}

func wasmVec(items ...[]byte) []byte {
	out := uleb(uint64(len(items)))
	for _, item := range items {
		out = append(out, item...)
	}
	return out
}

func wasmBytes(b []byte) []byte { return append(uleb(uint64(len(b))), b...) }

func probeModule(steps []probeStep) []byte {
	const dataStart, heapStart, pages = 1024, 256 * 1024, 32
	var data []byte
	text := func(s string) []byte { // pushes ptr and len
		at := int64(dataStart + len(data))
		data = append(data, s...)
		return append(append([]byte{0x42}, sleb(at)...), append([]byte{0x42}, sleb(int64(len(s)))...)...)
	}
	importIndex := map[string]int{}
	for i, f := range probeImports {
		importIndex[f.name] = i
	}
	call := func(name string) []byte { return append([]byte{0x10}, uleb(uint64(importIndex[name]))...) }

	digits := int64(dataStart)
	data = append(data, "01"...)
	run := func(entry string) []byte {
		var code []byte
		for _, step := range steps {
			code = append(code, text(entry+"/"+step.key)...)
			for _, arg := range step.args {
				code = append(code, text(arg)...)
			}
			code = append(code, call(step.fn)...)
			if probeImports[importIndex[step.fn]].typ != typeRead {
				// ok (0 or 1) becomes the text "0" or "1".
				code = append(code, 0xad, 0x42)
				code = append(code, sleb(digits)...)
				code = append(code, 0x7c, 0x42, 0x01)
			}
			code = append(code, call("storage_set")...)
			code = append(code, 0x1a)
		}
		return code
	}
	answer := `{"status":200,"headers":{},"body":null}`
	answerAt := int64(dataStart + len(data))
	data = append(data, answer...)

	heap := append([]byte{0x41}, sleb(heapStart)...)
	bodies := [][]byte{
		{0x23, 0x00, 0x23, 0x00, 0x20, 0x00, 0x6a, 0x24, 0x00}, // malloc: bump the heap pointer
		append(append([]byte{}, heap...), 0x24, 0x00),          // ResetAllocator
		run("init"),
		append(run("request"), append([]byte{0x42}, sleb(answerAt<<32|int64(len(answer)))...)...),
		run("event"),
	}
	exported := []struct {
		name string
		typ  int
	}{{"malloc", typeMalloc}, {"ResetAllocator", typePlain}, {"Init", typePlain}, {"HandleRequest", typeRequest}, {"HandleEvent", typeEvent}}

	var types, imports, functions, code [][]byte
	for _, t := range probeTypes {
		types = append(types, append(append([]byte{0x60}, wasmBytes(t[0])...), wasmBytes(t[1])...))
	}
	for _, f := range probeImports {
		entry := append(wasmBytes([]byte("paca")), wasmBytes([]byte(f.name))...)
		imports = append(imports, append(append(entry, 0x00), uleb(uint64(f.typ))...))
	}
	exports := [][]byte{append(wasmBytes([]byte("memory")), 0x02, 0x00)}
	for i, f := range exported {
		functions = append(functions, uleb(uint64(f.typ)))
		exports = append(exports, append(append(wasmBytes([]byte(f.name)), 0x00), uleb(uint64(len(probeImports)+i))...))
		body := append(append([]byte{0x00}, bodies[i]...), 0x0b)
		code = append(code, wasmBytes(body))
	}

	module := []byte{0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00}
	section := func(id byte, content []byte) {
		module = append(append(module, id), wasmBytes(content)...)
	}
	section(1, wasmVec(types...))
	section(2, wasmVec(imports...))
	section(3, wasmVec(functions...))
	section(5, wasmVec([]byte{0x00, pages}))
	section(6, wasmVec(append(append([]byte{wasmI32, 0x01}, heap...), 0x0b)))
	section(7, wasmVec(exports...))
	section(10, wasmVec(code...))
	section(11, wasmVec(append(append(append([]byte{0x00, 0x41}, sleb(dataStart)...), 0x0b), wasmBytes(data)...)))
	return module
}
