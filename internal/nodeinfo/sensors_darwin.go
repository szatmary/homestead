package nodeinfo

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"runtime"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// The SMC keys read, on an Intel Mac: the first of each list that the machine
// has. The CPU's are the whole package's sensor, and the one beside it; the
// others are the integrated GPU's, and each fan's actual speed.
var (
	smcCPUKeys = []string{"TCXC", "TC0P"}
	smcGPUKeys = []string{"TCGC"}
	smcFanKeys = []string{"F0Ac", "F1Ac"}
)

// readSensors reads an Intel Mac's sensors from its SMC, which any account
// may. An Apple silicon Mac names its sensors differently from model to
// model, and reports none here.
func readSensors() (Sensors, error) {
	if runtime.GOARCH != "amd64" {
		return Sensors{}, nil
	}
	c, err := openSMC()
	if err != nil {
		return Sensors{}, err
	}
	defer c.close()
	var s Sensors
	s.CPUCelsius = c.temperature(smcCPUKeys)
	s.GPUCelsius = c.temperature(smcGPUKeys)
	for _, key := range smcFanKeys {
		if rpm, ok := c.read(key); ok && rpm >= 0 {
			s.FanRPM = append(s.FanRPM, uint32(math.Round(rpm)))
		}
	}
	return s, nil
}

// readDrives reads none: a Mac gives no drive's temperature to an ordinary
// account.
func readDrives(context.Context) ([]DriveTemperature, error) { return nil, nil }

// iokit is the part of macOS's IOKit that reads the SMC.
type iokit struct {
	matching   func(name string) uintptr
	service    func(port uint32, matching uintptr) uint32
	open       func(service, task, kind uint32, conn *uint32) int32
	closeConn  func(conn uint32) int32
	release    func(object uint32) int32
	callStruct func(conn, selector uint32, in unsafe.Pointer, inSize uintptr, out unsafe.Pointer, outSize *uintptr) int32
	taskSelf   func() uint32
}

var loadIOKit = sync.OnceValues(func() (*iokit, error) {
	lib, err := purego.Dlopen("/System/Library/Frameworks/IOKit.framework/IOKit", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
	if err != nil {
		return nil, fmt.Errorf("loading IOKit: %w", err)
	}
	k := &iokit{}
	purego.RegisterLibFunc(&k.matching, lib, "IOServiceMatching")
	purego.RegisterLibFunc(&k.service, lib, "IOServiceGetMatchingService")
	purego.RegisterLibFunc(&k.open, lib, "IOServiceOpen")
	purego.RegisterLibFunc(&k.closeConn, lib, "IOServiceClose")
	purego.RegisterLibFunc(&k.release, lib, "IOObjectRelease")
	purego.RegisterLibFunc(&k.callStruct, lib, "IOConnectCallStructMethod")
	purego.RegisterLibFunc(&k.taskSelf, lib, "mach_task_self")
	return k, nil
})

// smcConn is an open connection to the SMC.
type smcConn struct {
	kit  *iokit
	conn uint32
}

func openSMC() (smcConn, error) {
	kit, err := loadIOKit()
	if err != nil {
		return smcConn{}, err
	}
	service := kit.service(0, kit.matching("AppleSMC"))
	if service == 0 {
		return smcConn{}, errors.New("this Mac has no AppleSMC service")
	}
	defer kit.release(service)
	c := smcConn{kit: kit}
	if code := kit.open(service, kit.taskSelf(), 0, &c.conn); code != 0 {
		return smcConn{}, fmt.Errorf("opening the SMC: IOKit error %#x", uint32(code))
	}
	return c, nil
}

func (c smcConn) close() { c.kit.closeConn(c.conn) }

// temperature is the first reading above zero of keys, or nil.
func (c smcConn) temperature(keys []string) *float64 {
	for _, key := range keys {
		if v, ok := c.read(key); ok && v > 0 {
			return &v
		}
	}
	return nil
}

// smcMessage is what the AppleSMC driver's one call takes and returns.
type smcMessage struct {
	key     uint32
	version struct {
		major, minor, build, reserved uint8
		release                       uint16
	}
	limits struct {
		version, length uint16
		cpu, gpu, mem   uint32
	}
	info struct {
		size, kind uint32
		attributes uint8
	}
	result, status, command uint8
	data                    uint32
	bytes                   [32]byte
}

const (
	smcHandleEvent = 2 // the driver's one call
	smcReadKey     = 5 // its commands
	smcReadKeyInfo = 9
)

// read is the value of an SMC key, and ok false for a key the machine lacks.
func (c smcConn) read(key string) (value float64, ok bool) {
	in := smcMessage{key: binary.BigEndian.Uint32([]byte(key)), command: smcReadKeyInfo}
	info, ok := c.call(&in)
	if !ok {
		return 0, false
	}
	in.info.size, in.command = info.info.size, smcReadKey
	out, ok := c.call(&in)
	if !ok {
		return 0, false
	}
	return smcValue(info.info.kind, out.bytes)
}

func (c smcConn) call(in *smcMessage) (out smcMessage, ok bool) {
	size := unsafe.Sizeof(out)
	code := c.kit.callStruct(c.conn, smcHandleEvent, unsafe.Pointer(in), unsafe.Sizeof(*in), unsafe.Pointer(&out), &size)
	return out, code == 0 && out.result == 0
}

// smcValue decodes a value of the kind the SMC says it is: "sp78", a signed
// fixed-point number with 8 bits of fraction; "flt ", a float; or "fpe2", an
// unsigned fixed-point number with 2 bits of fraction, as older fans have.
func smcValue(kind uint32, b [32]byte) (value float64, ok bool) {
	switch string(binary.BigEndian.AppendUint32(nil, kind)) {
	case "sp78":
		return float64(int16(binary.BigEndian.Uint16(b[:]))) / 256, true
	case "flt ":
		return float64(math.Float32frombits(binary.LittleEndian.Uint32(b[:]))), true
	case "fpe2":
		return float64(binary.BigEndian.Uint16(b[:])) / 4, true
	}
	return 0, false
}
