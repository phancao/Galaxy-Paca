package main

import (
	"encoding/json"
	"runtime"
	"unsafe"
)

// The host's data functions, exposed as routes so a test can send a statement
// through a real plugin and see what comes back:
//
//	POST .../sql/query  {"sql":..,"params":[..]} -> {"ok":bool,"result":{..}}
//	POST .../sql/exec   {"sql":..,"params":[..]} -> {"ok":bool,"rows":n,"error":..}
//	POST .../kv/set     {"key":..,"value":..}    -> {"ok":bool}
//	POST .../kv/get     {"key":..}               -> {"ok":bool,"value":..}
//	POST .../kv/delete  {"key":..}               -> {"ok":bool}
//	POST .../config/get {"key":..}               -> {"ok":bool,"value":..}

//go:wasmimport paca db_query
func hostDBQuery(sqlPtr, sqlLen, paramsPtr, paramsLen, resultPtrPtr, resultLenPtr uint64)

//go:wasmimport paca db_exec
func hostDBExec(sqlPtr, sqlLen, paramsPtr, paramsLen, rowsPtr, errPtrPtr, errLenPtr uint64)

//go:wasmimport paca storage_get
func hostStorageGet(keyPtr, keyLen, valuePtrPtr, valueLenPtr uint64)

//go:wasmimport paca storage_set
func hostStorageSet(keyPtr, keyLen, valuePtr, valueLen uint64) uint32

//go:wasmimport paca storage_delete
func hostStorageDelete(keyPtr, keyLen uint64) uint32

//go:wasmimport paca config_get
func hostConfigGet(keyPtr, keyLen, valuePtrPtr, valueLenPtr uint64)

type dataRequest struct {
	SQL    string          `json:"sql"`
	Params json.RawMessage `json:"params"`
	Key    string          `json:"key"`
	Value  string          `json:"value"`
}

type dataResponse struct {
	OK     bool            `json:"ok"`
	Rows   uint64          `json:"rows,omitempty"`
	Error  string          `json:"error,omitempty"`
	Value  string          `json:"value,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}

func textAt(s []byte) (uint64, uint64) {
	return uint64(uintptr(unsafe.Pointer(unsafe.SliceData(s)))), uint64(len(s))
}

func cell[T any](p *T) uint64 { return uint64(uintptr(unsafe.Pointer(p))) }

func routeData(path string, body []byte) (hostResponse, bool) {
	var req dataRequest
	_ = json.Unmarshal(body, &req)
	sqlText, params := []byte(req.SQL), []byte(req.Params)
	key, value := []byte(req.Key), []byte(req.Value)
	sqlPtr, sqlLen := textAt(sqlText)
	paramsPtr, paramsLen := textAt(params)
	keyPtr, keyLen := textAt(key)
	valuePtr, valueLen := textAt(value)

	// Heap cells the host writes into: new keeps them out of a moving stack.
	outPtr, outLen, rows := new(uint32), new(uint32), new(uint64)
	var resp dataResponse
	switch path {
	case "sql/query":
		hostDBQuery(sqlPtr, sqlLen, paramsPtr, paramsLen, cell(outPtr), cell(outLen))
		resp.OK = *outLen > 0
		resp.Result = bytesAt(*outPtr, *outLen)
	case "sql/exec":
		hostDBExec(sqlPtr, sqlLen, paramsPtr, paramsLen, cell(rows), cell(outPtr), cell(outLen))
		resp.OK = *outLen == 0
		resp.Rows = *rows
		resp.Error = string(bytesAt(*outPtr, *outLen))
	case "kv/set":
		resp.OK = hostStorageSet(keyPtr, keyLen, valuePtr, valueLen) == 1
	case "kv/get":
		hostStorageGet(keyPtr, keyLen, cell(outPtr), cell(outLen))
		resp.OK = *outLen > 0
		resp.Value = string(bytesAt(*outPtr, *outLen))
	case "config/get":
		hostConfigGet(keyPtr, keyLen, cell(outPtr), cell(outLen))
		resp.OK = *outLen > 0
		resp.Value = string(bytesAt(*outPtr, *outLen))
	case "kv/delete":
		resp.OK = hostStorageDelete(keyPtr, keyLen) == 1
	default:
		return hostResponse{}, false
	}
	runtime.KeepAlive(sqlText)
	runtime.KeepAlive(params)
	runtime.KeepAlive(key)
	runtime.KeepAlive(value)

	out, _ := json.Marshal(resp)
	return hostResponse{Status: 200, Headers: jsonHeaders(), Body: out}, true
}
