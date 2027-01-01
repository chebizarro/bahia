// signet-backend-admission is the gateway's private RAM-key admission transport.
package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/adapters/signet"
)

type admissionCaller interface {
	Call(context.Context, string, string, json.RawMessage) (json.RawMessage, error)
	Close()
}

type request struct {
	ID      string          `json:"id"`
	Command string          `json:"command"`
	Params  json.RawMessage `json:"params"`
}

type response struct {
	ID     string                        `json:"id"`
	OK     bool                          `json:"ok"`
	Result json.RawMessage               `json:"result,omitempty"`
	Error  *signet.BackendAdmissionError `json:"error,omitempty"`
}

func readFrame(r io.Reader) ([]byte, error) {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(header[:])
	if n == 0 || n > signet.BackendAdmissionMaxFrame {
		return nil, errors.New("invalid_frame")
	}
	body := make([]byte, n)
	_, err := io.ReadFull(r, body)
	return body, err
}

func writeFrame(w io.Writer, value any) error {
	body, err := json.Marshal(value)
	if err != nil || len(body) == 0 || len(body) > signet.BackendAdmissionMaxFrame {
		return errors.New("invalid_frame")
	}
	frame := make([]byte, 4+len(body))
	binary.BigEndian.PutUint32(frame, uint32(len(body)))
	copy(frame[4:], body)
	for len(frame) > 0 {
		n, err := w.Write(frame)
		if err != nil {
			return err
		}
		if n <= 0 || n > len(frame) {
			return io.ErrShortWrite
		}
		frame = frame[n:]
	}
	return nil
}

func serve(ctx context.Context, r io.Reader, w io.Writer, client admissionCaller) error {
	defer client.Close()
	var budget signet.BackendAdmissionBudget
	for {
		body, err := readFrame(r)
		if err == io.EOF {
			return nil
		}
		if err != nil || ctx.Err() != nil {
			return errors.New("input_closed")
		}
		var req request
		if err := signet.DecodeBackendAdmissionJSON(body, &req); err != nil {
			return errors.New("invalid_request")
		}
		var envelope map[string]json.RawMessage
		if err := signet.DecodeBackendAdmissionJSON(body, &envelope); err != nil || len(envelope) != 3 {
			return errors.New("invalid_request")
		}
		id, err := uuid.Parse(req.ID)
		if err != nil || id.String() != req.ID {
			return errors.New("invalid_correlation")
		}
		var params map[string]json.RawMessage
		if err := signet.DecodeBackendAdmissionJSON(req.Params, &params); err != nil || params == nil {
			return errors.New("invalid_request")
		}
		if err := budget.Admit(req.ID, req.Command); err != nil {
			var quota *signet.BackendAdmissionError
			if !errors.As(err, &quota) || quota.Kind != "refused" || quota.Reason != "quota" {
				return errors.New("invalid_correlation")
			}
			if err := writeFrame(w, response{ID: req.ID, OK: false, Error: quota}); err != nil {
				return errors.New("output_closed")
			}
			continue
		}
		if req.Command == "close" {
			if len(params) != 0 {
				return errors.New("invalid_request")
			}
			return writeFrame(w, response{ID: req.ID, OK: true, Result: json.RawMessage(`{"closed":true}`)})
		}
		result, err := client.Call(ctx, req.ID, req.Command, req.Params)
		if err == nil {
			if err := writeFrame(w, response{ID: req.ID, OK: true, Result: result}); err != nil {
				return errors.New("output_closed")
			}
			continue
		}
		var refusal *signet.BackendAdmissionError
		if !errors.As(err, &refusal) {
			refusal = &signet.BackendAdmissionError{Kind: "transport", Reason: "unavailable"}
		}
		if err := writeFrame(w, response{ID: req.ID, OK: false, Error: refusal}); err != nil {
			return errors.New("output_closed")
		}
		if refusal.Kind == "transport" {
			return errors.New("transport_failed")
		}
	}
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
	flags := flag.NewFlagSet("signet-backend-admission", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	configPath := flags.String("config", "", "public admission config")
	if err := flags.Parse(args); err != nil || *configPath == "" || flags.NArg() != 0 {
		return errors.New("config_required")
	}
	file, err := os.Open(*configPath)
	if err != nil {
		return errors.New("config_unreadable")
	}
	body, err := io.ReadAll(io.LimitReader(file, signet.BackendAdmissionMaxFrame+1))
	closeErr := file.Close()
	if err != nil || closeErr != nil {
		return errors.New("config_unreadable")
	}
	config, err := signet.ParseBackendAdmissionConfig(body)
	if err != nil {
		return errors.New("config_invalid")
	}
	client, err := signet.NewBackendAdmissionClient(ctx, config)
	if err != nil {
		return errors.New("transport_failed")
	}
	return serve(ctx, stdin, stdout, client)
}

func main() {
	// Core files persist RAM, including the boot key. Failure to disable them
	// is a startup failure, never a warning or a fallback.
	if err := disableCoreDumps(); err != nil {
		fmt.Fprintln(os.Stderr, "disable_core_dumps_failed")
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		if err := os.Stdin.Close(); err != nil {
			fmt.Fprintln(os.Stderr, "stdin_close_failed")
		}
	}()
	if err := run(ctx, os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(1)
	}
}
