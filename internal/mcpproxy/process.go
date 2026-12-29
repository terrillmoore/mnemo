package mcpproxy

import (
	"bufio"
	"context"
	"io"
	"os/exec"
	"time"
)

type frame struct {
	data []byte
	err  error
}

func readFrames(ctx context.Context, in io.Reader, out chan<- frame) {
	defer close(out)
	reader := bufio.NewReader(in)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			if line[len(line)-1] == '\n' {
				line = line[:len(line)-1]
			}
			line = append([]byte(nil), line...)
			select {
			case out <- frame{data: line}:
			case <-ctx.Done():
				return
			}
		}
		if err == io.EOF {
			return
		}
		if err != nil {
			select {
			case out <- frame{err: err}:
			case <-ctx.Done():
			}
			return
		}
	}
}

type child struct {
	cmd    *exec.Cmd
	cancel context.CancelFunc
	input  io.WriteCloser
	output io.ReadCloser
	rx     chan frame
	tx     chan []byte
	broken chan error
}

func startChild(ctx context.Context, argv []string, stderr io.Writer) (*child, error) {
	ctx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stderr = stderr
	cmd.WaitDelay = time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		_ = stdin.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, err
	}
	c := &child{
		cmd: cmd, cancel: cancel, input: stdin, output: stdout,
		rx: make(chan frame), tx: make(chan []byte, maxPending), broken: make(chan error, 1),
	}
	go readFrames(ctx, stdout, c.rx)
	go func() {
		for {
			select {
			case line := <-c.tx:
				if err := writeFrame(stdin, line); err != nil {
					c.broken <- err
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	return c, nil
}

func (c *child) stop() {
	c.cancel()
	_ = c.input.Close()
	_ = c.output.Close()
	_ = c.cmd.Wait()
}

func writeFrame(out io.Writer, data []byte) error {
	if _, err := out.Write(data); err != nil {
		return err
	}
	_, err := io.WriteString(out, "\n")
	return err
}
