//go:build linux

// Command modelserver is the demo workload: a stack of dense layers with random
// weights, served over HTTP on a Unix socket. It is not a useful model. It has
// what matters for isolation experiments: weights that take real memory and a
// forward pass that splits work across threads and waits for all of them.
package main

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const magic = "PMD1"

type model struct {
	dim, layers, threads int
	w                    []float32 // layers x dim x dim
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: modelserver gen|serve [flags]")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "gen":
		err = gen(os.Args[2:])
	case "serve":
		err = serve(os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "modelserver:", err)
		os.Exit(1)
	}
}

func gen(args []string) error {
	fs := flag.NewFlagSet("gen", flag.ExitOnError)
	dim := fs.Int("dim", 512, "width of every layer")
	layers := fs.Int("layers", 8, "number of layers")
	out := fs.String("out", "model.bin", "output file")
	_ = fs.Parse(args)
	f, err := os.Create(*out)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	w.WriteString(magic)
	binary.Write(w, binary.LittleEndian, [2]uint32{uint32(*dim), uint32(*layers)})
	r := rand.New(rand.NewPCG(1, 2))
	row := make([]float32, *dim)
	for i := 0; i < *layers**dim; i++ {
		for j := range row {
			row[j] = r.Float32()*2 - 1
		}
		binary.Write(w, binary.LittleEndian, row)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	return f.Close()
}

// load reads the weights into private memory, or with useMmap maps the file.
// The two are charged to a cgroup differently: see the README.
func load(path string, useMmap bool) (*model, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	head := make([]byte, 12)
	if _, err := io.ReadFull(f, head); err != nil || string(head[:4]) != magic {
		return nil, errors.New("not a model file")
	}
	m := &model{dim: int(binary.LittleEndian.Uint32(head[4:])), layers: int(binary.LittleEndian.Uint32(head[8:]))}
	n := m.dim * m.dim * m.layers
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if n <= 0 || st.Size() != int64(12+4*n) {
		return nil, fmt.Errorf("size %d does not match dim %d, %d layers", st.Size(), m.dim, m.layers)
	}
	if useMmap {
		b, err := syscall.Mmap(int(f.Fd()), 0, int(st.Size()), syscall.PROT_READ, syscall.MAP_SHARED)
		if err != nil {
			return nil, err
		}
		m.w = unsafe.Slice((*float32)(unsafe.Pointer(&b[12])), n)
		return m, nil
	}
	m.w = make([]float32, n)
	_, err = io.ReadFull(f, unsafe.Slice((*byte)(unsafe.Pointer(&m.w[0])), 4*n))
	return m, err
}

// forward runs the layers, splitting each matrix-vector product by rows and
// joining after every layer, as threaded BLAS does.
func (m *model) forward(seed uint64) (argmax int, value float32) {
	r := rand.New(rand.NewPCG(seed, 7))
	x, y := make([]float32, m.dim), make([]float32, m.dim)
	for i := range x {
		x[i] = r.Float32()
	}
	scale := float32(1 / math.Sqrt(float64(m.dim)))
	for l := 0; l < m.layers; l++ {
		w := m.w[l*m.dim*m.dim:]
		rows := func(lo, hi int) {
			for i := lo; i < hi; i++ {
				var s float32
				row := w[i*m.dim : (i+1)*m.dim]
				for j, v := range row {
					s += v * x[j]
				}
				y[i] = max(s*scale, 0)
			}
		}
		var wg sync.WaitGroup
		per := (m.dim + m.threads - 1) / m.threads
		for lo := per; lo < m.dim; lo += per {
			wg.Add(1)
			go func() {
				defer wg.Done()
				rows(lo, min(lo+per, m.dim))
			}()
		}
		rows(0, min(per, m.dim))
		wg.Wait()
		x, y = y, x
	}
	for i, v := range x {
		if v > value {
			argmax, value = i, v
		}
	}
	return argmax, value
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	weights := fs.String("weights", "/models/model.bin", "model file")
	socket := fs.String("socket", "/run/pod/model.sock", "unix socket to listen on")
	threads := fs.Int("threads", 0, "threads per forward pass (0: GOMAXPROCS)")
	useMmap := fs.Bool("mmap", false, "map the weights instead of reading them")
	_ = fs.Parse(args)
	if *threads <= 0 {
		*threads = runtime.GOMAXPROCS(0)
	}
	start := time.Now()
	m, err := load(*weights, *useMmap)
	if err != nil {
		return err
	}
	m.threads = *threads
	m.forward(0) // touches every weight, so mapped files are faulted in now

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"ok": true, "threads": m.threads, "gomaxprocs": runtime.GOMAXPROCS(0), "cpus_visible": runtime.NumCPU(),
			"weight_bytes": 4 * len(m.w), "load_ms": time.Since(start).Milliseconds(),
		})
	})
	mux.HandleFunc("POST /infer", func(w http.ResponseWriter, r *http.Request) {
		seed, err := strconv.ParseUint(r.URL.Query().Get("seed"), 10, 64)
		if err != nil {
			http.Error(w, "seed must be an unsigned integer", http.StatusBadRequest)
			return
		}
		t := time.Now()
		i, v := m.forward(seed)
		json.NewEncoder(w).Encode(map[string]any{"argmax": i, "value": v, "infer_ms": float64(time.Since(t).Microseconds()) / 1000})
	})

	_ = os.Remove(*socket)
	ln, err := net.Listen("unix", *socket)
	if err != nil {
		return err
	}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-stop
		srv.Close()
	}()
	fmt.Fprintf(os.Stderr, "modelserver: %d MB of weights, %d threads, listening on %s\n", 4*len(m.w)>>20, m.threads, *socket)
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
