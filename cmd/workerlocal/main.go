package main

import (
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"

	rclient "github.com/bazelbuild/remote-apis-sdks/go/pkg/client"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/command"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/digest"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/filemetadata"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/outerr"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/rexec"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/uploadinfo"
)

func main() {
	flag.Parse()
	args := flag.Args()
	if os.Getenv("RBE_WORKER") == "" {
		local(args)
		return
	}
	exitCode, err := remote()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Unable to run remote: %v\n", err)
	}
	os.Exit(exitCode)
}

func local(args []string) (int, error) {
	if len(args) != 3 {
		return 1, fmt.Errorf("invalid command")
	}
	if args[0] != "spawnclient" {
		return 1, fmt.Errorf("invalid command")
	}

	inFd, err := parseFd(args[1])
	if err != nil {
		return 1, err
	}
	outFd, err := parseFd(args[2])
	if err != nil {
		return 1, err
	}

	for {
		buf := make([]byte, 4)
		inFd.Read(buf)
		mtype := binary.NativeEndian.Uint32(buf)
		switch mtype {
		case 1:
			data, err := readString(inFd)
			if err != nil {
				if errors.Is(err, io.EOF) {
					return 0, nil
				}
				return 1, err
			}
			outBlob, err := runRemote(context.Background(), data)
			if err != nil {
				return 1, err
			}
			_, err = outFd.Write(outBlob)
			if err != nil {
				return 1, err
			}
		default:
			return 0, nil
		}
	}
}

func remote() (int, error) {
	inPipeR, inPipeW, err := os.Pipe()
	if err != nil {
		return 1, err
	}
	outPipeR, outPipeW, err := os.Pipe()
	if err != nil {
		return 1, err
	}
	inBlob, err := os.ReadFile("input.bin")
	if err != nil {
		return 1, err
	}
	outFile, err := os.Create("output.bin")
	if err != nil {
		return 1, err
	}
	go func() {
		inPipeW.Write(inBlob)
	}()
	go func() {
		io.Copy(outFile, outPipeR)
	}()

	cmd := exec.Command("/home/runner/bin/Runner.Worker", "spawnclient", strconv.FormatUint(uint64(inPipeR.Fd()), 10), strconv.FormatUint(uint64(outPipeW.Fd()), 10))
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.ExtraFiles = []*os.File{inPipeR, outPipeW}
	if err := cmd.Run(); err != nil {
		return cmd.ProcessState.ExitCode(), err
	}
	return cmd.ProcessState.ExitCode(), nil
}
func runRemote(ctx context.Context, inputBlob []byte) ([]byte, error) {
	instanceName := os.Getenv("RBE_INSTANCE")
	service := os.Getenv("RBE_SERVICE")
	containerImage := os.Getenv("RBE_IMAGE")
	rc, err := rclient.NewClient(ctx, instanceName, rclient.DialParams{
		Service:               service,
		UseApplicationDefault: true,
	})
	if err != nil {
		return nil, err
	}
	client := rexec.Client{
		FileMetadataCache: filemetadata.NewSingleFlightCache(),
		GrpcClient:        rc,
	}

	var ues []*uploadinfo.Entry
	var vis []*command.VirtualInput

	execPath, err := os.Executable()
	if err != nil {
		return nil, err
	}

	execDg, err := digest.NewFromFile(execPath)
	if err != nil {
		return nil, err
	}
	ue := uploadinfo.EntryFromFile(execDg, execPath)
	ues = append(ues, ue)
	vis = append(vis, &command.VirtualInput{
		Path:   "workerremote",
		Digest: execDg.String(),
	})

	inputUe := uploadinfo.EntryFromBlob(inputBlob)
	ues = append(ues, inputUe)
	vis = append(vis, &command.VirtualInput{
		Path:   "input.bin",
		Digest: inputUe.Digest.String(),
	})

	er, err := os.MkdirTemp("", "rberunner")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(er)
	cmd := &command.Command{
		Args: []string{
			"./workerremote",
		},
		InputSpec: &command.InputSpec{
			VirtualInputs: vis,
		},
		ExecRoot: er,
		OutputFiles: []string{
			"output.bin",
		},
		OutputDirs: []string{
			"action_outputs",
		},
		Platform: map[string]string{
			"dockerNetwork":   "standard",
			"container-image": "docker://" + containerImage,
			"dockerRuntime":   "runc",
		},
	}
	opt := &command.ExecutionOptions{
		StreamOutErr:    true,
		AcceptCached:    false,
		DownloadOutputs: false,
	}
	oe := outerr.NewStreamOutErr(os.Stdout, os.Stderr)

	ec, err := client.NewContext(ctx, cmd, opt, oe)
	if err != nil {
		return nil, err
	}
	ec.ExecuteRemotely()
	if !ec.Result.IsOk() {
		return nil, ec.Result.Err
	}
	outFiles, err := ec.GetOutputFileDigests(false)
	if err != nil {
		return nil, err
	}
	outputBinDg, ok := outFiles["output.bin"]
	if !ok {
		return nil, fmt.Errorf("output.bin not found")
	}
	outputBinBlob, _, err := rc.ReadBlob(ctx, outputBinDg)
	if err != nil {
		return nil, err
	}
	return outputBinBlob, nil
}

func readString(inFd *os.File) ([]byte, error) {
	buf := make([]byte, 4)
	_, err := inFd.Read(buf)
	if err != nil {
		return nil, err
	}
	length := binary.NativeEndian.Uint32(buf)
	buf = make([]byte, length)
	_, err = inFd.Read(buf)
	if err != nil {
		return nil, err
	}
	return buf, nil
}

func parseFd(fsStr string) (*os.File, error) {
	fd, err := strconv.Atoi(fsStr)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), "fd"), nil
}
