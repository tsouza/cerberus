package xcerb

import (
	"encoding/binary"
	"errors"
	"math"
	"os"
	"sync"
	"testing"

	"github.com/bytecodealliance/wasmtime-go/v48"
)

// modulePath is the module cerberus embeds.
const modulePath = "../../internal/xcerb/xcerb.wasm"

// bufferSize is the size of BUFFERED_V1's buffer: two 4-byte little-endian
// fields, the data's address and length.
const (
	bufferSize   = 8
	bufferLength = 4
)

// engine compiles and runs the module.
var engine = wasmtime.NewEngine()

// module is the module compiled once for every test.
var module = sync.OnceValues(func() (*wasmtime.Module, error) {
	code, err := os.ReadFile(modulePath)
	if err != nil {
		return nil, err
	}
	return wasmtime.NewModule(engine, code)
})

// instance is one instantiation of the module, called as ClickHouse calls it.
type instance struct {
	store           *wasmtime.Store
	memory          *wasmtime.Memory
	create, destroy *wasmtime.Func
	inst            *wasmtime.Instance
}

func newInstance(t *testing.T) *instance {
	t.Helper()
	m, err := module()
	if err != nil {
		t.Fatal(err)
	}
	store := wasmtime.NewStore(engine)
	inst, err := wasmtime.NewInstance(store, m, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &instance{
		store:   store,
		memory:  inst.GetExport(store, "memory").Memory(),
		create:  inst.GetFunc(store, "clickhouse_create_buffer"),
		destroy: inst.GetFunc(store, "clickhouse_destroy_buffer"),
		inst:    inst,
	}
}

// errNull is a call answered with a null buffer, which ClickHouse fails the
// query for.
var errNull = errors.New("the kernel answered a null buffer")

// call runs export over a block of rows encoded as input, and returns the
// bytes of its answer.
func (i *instance) call(export string, input []byte, rows int32) ([]byte, error) {
	in, err := i.create.Call(i.store, int32(len(input)))
	if err != nil {
		return nil, err
	}
	copy(i.data(in.(int32)), input)
	out, err := i.inst.GetFunc(i.store, export).Call(i.store, in, rows)
	if err != nil {
		return nil, err
	}
	var answer []byte
	if out.(int32) == 0 {
		err = errNull
	} else {
		answer = append(answer, i.data(out.(int32))...)
		if _, err := i.destroy.Call(i.store, out); err != nil {
			return nil, err
		}
	}
	if _, err := i.destroy.Call(i.store, in); err != nil {
		return nil, err
	}
	return answer, err
}

// data is the memory the buffer at address names.
func (i *instance) data(address int32) []byte {
	memory := i.memory.UnsafeData(i.store)
	buffer := memory[uint32(address):][:bufferSize]
	start := binary.LittleEndian.Uint32(buffer)
	return memory[start:][:binary.LittleEndian.Uint32(buffer[bufferLength:])]
}

// appendArray appends values as RowBinary writes an Array(Float64).
func appendArray(b []byte, values []float64) []byte {
	b = binary.AppendUvarint(b, uint64(len(values)))
	for _, v := range values {
		b = binary.LittleEndian.AppendUint64(b, math.Float64bits(v))
	}
	return b
}
