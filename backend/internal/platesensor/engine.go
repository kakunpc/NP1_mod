package platesensor

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"time"

	"github.com/np1-control-center/ncc/internal/plate"
)

// Engine wire protocol (stdin/stdout of the helper process):
//
//	request : "NPF1" | u32 width | u32 height | u32 format(1=NV12) | u64 seq | pixels
//	mapped  : "NPM1" | same header, with the pixels in the negotiated frame buffer
//	reply   : one JSON line {"seq":n,"ms":f,"plates":[...],"error":""}
//
// The helper first prints {"ready":true,"engine":"…","backend":"…"} or
// {"ready":false,"error":"…"} and must not print anything else on stdout.
const (
	protocolMagic = "NPF1"
	mappedMagic   = "NPM1"
	formatNV12    = 1
	maxReplyBytes = 256 * 1024
)

type EnginePlate struct {
	passingPrimaryFrame string
	ClassPrefixConflict bool               `json:"classPrefixConflict,omitempty"`
	TextDesignator      bool               `json:"textDesignator,omitempty"`
	FieldScores         *[3]float64        `json:"fieldScores,omitempty"`
	FieldProofs         *[3]bool           `json:"fieldProofs,omitempty"`
	Box                 [4]int             `json:"box"`
	Score               float64            `json:"score"`
	Reading             plate.Reading      `json:"reading"`
	Verifier            *plate.Reading     `json:"verifier,omitempty"`
	Localized           *plate.Reading     `json:"localized,omitempty"`
	Legacy              *plate.Reading     `json:"legacy,omitempty"`
	SequenceNumber      string             `json:"ctc,omitempty"`
	NumberScores        map[string]float64 `json:"numberScores,omitempty"`
	LegacyScores        map[string]float64 `json:"legacyScores,omitempty"`
	DigitEdges          *float64           `json:"digitEdges,omitempty"`

	// Region log-likelihood excess of the leading candidates over the next
	// one on a fully read frame; summed over a track to fill a blank region.
	RegionEvidence map[string]float64 `json:"regionEvidence,omitempty"`

	// Evidence from the digit classifier used to delay an uncertain first save.
	LocalizedLeadConflict string `json:"localizedLeadConflict,omitempty"`

	// Supplemental evidence used when recovering a moving plate.
	MotionDigitEdges       *float64 `json:"motionDigitEdges,omitempty"`
	MotionSequenceVerified bool     `json:"motionSequenceVerified,omitempty"`

	appearance     []byte
	continuityView []byte
}

type EngineReply struct {
	Seq           uint64           `json:"seq"`
	MS            float64          `json:"ms"`
	Plates        []EnginePlate    `json:"plates"`
	OCR           []EngineOCRReply `json:"ocr,omitempty"`
	OCRQueued     bool             `json:"ocrQueued,omitempty"`
	OCRPending    int              `json:"ocrPending,omitempty"`
	OCRDropped    []uint64         `json:"ocrDropped,omitempty"`
	OCRSuppressed uint64           `json:"ocrSuppressed,omitempty"`
	Error         string           `json:"error"`
	Backend       string           `json:"backend,omitempty"`
}

// EngineOCRReply carries recognition evidence produced asynchronously for an
// earlier detector frame. Geometry in the regular reply is never delayed by it.
type EngineOCRReply struct {
	Seq    uint64        `json:"seq"`
	MS     float64       `json:"ms"`
	Plates []EnginePlate `json:"plates"`
	Error  string        `json:"error,omitempty"`
}

type EngineInfo struct {
	Ready        bool   `json:"ready"`
	Engine       string `json:"engine"`
	Backend      string `json:"backend"`
	Error        string `json:"error"`
	SharedFrames bool   `json:"sharedFrames"`
}

type Engine interface {
	Info() EngineInfo
	Process(ctx context.Context, seq uint64, nv12 []byte, width, height int) (EngineReply, error)
	Close() error
}

type frameProcessor func(context.Context, uint64, []byte, int, int) (EngineReply, error)

type mappedFrameEngine interface {
	withMappedFrame(func([]byte, frameProcessor) error) (bool, error)
}

type processEngine struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	lines  *bufio.Reader
	info   EngineInfo
	mu     sync.Mutex
	header [24]byte
	mapped *engineFrameBuffer
}

type engineFrameBuffer struct {
	pixels  []byte
	release func()
}

// StartProcessEngine launches the helper and waits for its ready line.
func StartProcessEngine(ctx context.Context, path string, args []string, startup time.Duration) (Engine, error) {
	cmd := exec.Command(path, args...)
	mapped, file := prepareEngineFrameBuffer(cmd)
	if file != nil {
		defer file.Close()
	}
	defer func() {
		if mapped != nil {
			mapped.release()
		}
	}()
	stdin, e := cmd.StdinPipe()
	if e != nil {
		return nil, e
	}
	stdout, e := cmd.StdoutPipe()
	if e != nil {
		return nil, e
	}
	if e = cmd.Start(); e != nil {
		return nil, e
	}
	p := &processEngine{cmd: cmd, stdin: stdin, lines: bufio.NewReaderSize(stdout, 64*1024)}
	type result struct {
		info EngineInfo
		err  error
	}
	ready := make(chan result, 1)
	go func() {
		line, e := readLine(p.lines)
		var info EngineInfo
		if e == nil {
			e = json.Unmarshal(line, &info)
		}
		ready <- result{info, e}
	}()
	select {
	case r := <-ready:
		if r.err != nil || !r.info.Ready {
			p.Close()
			if r.err == nil {
				r.err = errors.New(r.info.Error)
			}
			return nil, fmt.Errorf("engine not ready: %w", r.err)
		}
		p.info = r.info
		if r.info.SharedFrames && mapped != nil {
			p.mapped, mapped = mapped, nil
		}
		p.info.SharedFrames = p.mapped != nil
		return p, nil
	case <-time.After(startup):
		p.Close()
		return nil, errors.New("engine startup timed out")
	case <-ctx.Done():
		p.Close()
		return nil, ctx.Err()
	}
}

func readLine(r *bufio.Reader) ([]byte, error) {
	var out []byte
	for {
		chunk, prefix, e := r.ReadLine()
		if e != nil {
			return nil, e
		}
		out = append(out, chunk...)
		if len(out) > maxReplyBytes {
			return nil, errors.New("engine reply too large")
		}
		if !prefix {
			return out, nil
		}
	}
}

func (p *processEngine) Info() EngineInfo { return p.info }

func (p *processEngine) withMappedFrame(use func([]byte, frameProcessor) error) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.mapped == nil {
		return false, nil
	}
	// Keep the mapping alive until inference and frame caching finish.
	return true, use(p.mapped.pixels, p.processLocked)
}

func (p *processEngine) Process(ctx context.Context, seq uint64, nv12 []byte, width, height int) (EngineReply, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.processLocked(ctx, seq, nv12, width, height)
}

func (p *processEngine) processLocked(ctx context.Context, seq uint64, nv12 []byte, width, height int) (EngineReply, error) {
	copy(p.header[0:4], protocolMagic)
	mapped := p.mapped != nil && width == FrameWidth && height == FrameHeight
	if mapped {
		if len(nv12) < FrameBytes {
			return EngineReply{}, io.ErrUnexpectedEOF
		}
		if &nv12[0] != &p.mapped.pixels[0] {
			copy(p.mapped.pixels, nv12[:FrameBytes])
		}
		copy(p.header[0:4], mappedMagic)
	}
	binary.LittleEndian.PutUint32(p.header[4:], uint32(width))
	binary.LittleEndian.PutUint32(p.header[8:], uint32(height))
	binary.LittleEndian.PutUint32(p.header[12:], formatNV12)
	binary.LittleEndian.PutUint64(p.header[16:], seq)
	type result struct {
		reply EngineReply
		err   error
	}
	done := make(chan result, 1)
	go func() {
		if _, e := p.stdin.Write(p.header[:]); e != nil {
			done <- result{err: e}
			return
		}
		if !mapped {
			if _, e := p.stdin.Write(nv12[:width*height*3/2]); e != nil {
				done <- result{err: e}
				return
			}
		}
		line, e := readLine(p.lines)
		var reply EngineReply
		if e == nil {
			e = json.Unmarshal(line, &reply)
		}
		if e == nil && reply.Seq != seq {
			e = fmt.Errorf("engine replied to frame %d, expected %d", reply.Seq, seq)
		}
		done <- result{reply, e}
	}()
	select {
	case r := <-done:
		return r.reply, r.err
	case <-ctx.Done():
		// The protocol position is unknown now; the caller must restart us.
		p.kill()
		return EngineReply{}, ctx.Err()
	}
}

func (p *processEngine) kill() {
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
}

func (p *processEngine) Close() error {
	defer func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.mapped != nil {
			p.mapped.release()
			p.mapped = nil
		}
	}()
	_ = p.stdin.Close()
	exited := make(chan error, 1)
	go func() { exited <- p.cmd.Wait() }()
	select {
	case e := <-exited:
		return e
	case <-time.After(2 * time.Second):
		p.kill()
		return <-exited
	}
}
