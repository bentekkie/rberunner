package main

import (
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"

	rclient "github.com/bazelbuild/remote-apis-sdks/go/pkg/client"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/command"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/filemetadata"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/outerr"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/rexec"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/uploadinfo"

	"github.com/bentekkie/rberunner/pkg/outputs"
)

const dotRunnerContent = `{"workFolder": "/b/f/w/_work"}`

func main() {
	flag.Parse()
	args := flag.Args()
	var exitCode int
	var err error
	if os.Getenv("RBE_WORKER") != "" {
		exitCode, err = remote()
	} else {
		exitCode, err = local(args)
	}
	if err != nil {
		fmt.Printf("Unable to run: %v\n", err)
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
			fmt.Printf("Got message type 1\n")
			data, err := readString(inFd)
			if err != nil {
				if errors.Is(err, io.EOF) {
					return 0, nil
				}
				return 1, err
			}
			fmt.Printf("Read input blob with len %d\n", len(data))
			ctx, cancel := context.WithCancel(context.Background())
			go func() {
				fmt.Printf("Keep listening for cancel\n")
				buf := make([]byte, 4)
				inFd.Read(buf)
				fmt.Printf("Cancel received\n")
				cancel()
			}()
			outBlob, exitCode, err := runRemote(ctx, data)
			if err != nil {
				return exitCode, err
			}
			if len(outBlob) > 0 {
				fmt.Printf("Got output blob with len %d\n", len(outBlob))
				_, err = outFd.Write(outBlob)
				if err != nil {
					return 1, err
				}
				fmt.Printf("Wrote output blob\n")
			}
			return exitCode, nil
		default:
			return 0, nil
		}
	}
}

func remote() (int, error) {
	inputBlob, err := os.ReadFile("input.bin")
	if err != nil {
		return 1, err
	}
	if os.Remove("input.bin") != nil {
		return 1, err
	}
	inPipeR, inPipeW, err := os.Pipe()
	if err != nil {
		return 1, err
	}
	outPipeR, outPipeW, err := os.Pipe()
	if err != nil {
		return 1, err
	}
	go func() {
		buf := make([]byte, 4)
		binary.NativeEndian.PutUint32(buf, 1)
		inPipeW.Write(buf)
		buf = make([]byte, 4)
		binary.NativeEndian.PutUint32(buf, uint32(len(inputBlob)))
		inPipeW.Write(buf)
		inPipeW.Write(inputBlob)
	}()
	outputFile, err := os.Create("output.bin")
	if err != nil {
		return 1, err
	}
	go func() {
		io.Copy(outputFile, outPipeR)
	}()
	cmd := exec.Command("/home/runner/bin/Runner.Worker.real", "spawnclient", "3", "4")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.ExtraFiles = []*os.File{inPipeR, outPipeW}
	if err := cmd.Start(); err != nil {
		return cmd.ProcessState.ExitCode(), err
	}
	inPipeR.Close()
	outPipeW.Close()
	if err := cmd.Wait(); err != nil {
		if cmd.ProcessState.ExitCode() >= 100 && cmd.ProcessState.ExitCode() <= 105 {
			return cmd.ProcessState.ExitCode(), nil
		}
		return cmd.ProcessState.ExitCode(), err
	}
	return cmd.ProcessState.ExitCode(), nil
}

func readEnvFile() error {
	envFileBlob, err := os.ReadFile("/home/runner/.env")
	if err != nil {
		return err
	}
	for line := range strings.SplitSeq(string(envFileBlob), "\n") {
		parts := strings.SplitN(line, "=", 2)
		if len(parts) == 2 {
			os.Setenv(parts[0], parts[1])
		}
	}
	return nil
}

func runRemote(ctx context.Context, inputBlob []byte) ([]byte, int, error) {
	if err := readEnvFile(); err != nil {
		return nil, 1, err
	}
	instanceName := os.Getenv("RBE_INSTANCE")
	service := os.Getenv("RBE_SERVICE")
	containerImage := os.Getenv("RBE_IMAGE")
	rc, err := rclient.NewClient(ctx, instanceName, rclient.DialParams{
		Service:               service,
		UseApplicationDefault: true,
	})
	if err != nil {
		return nil, 1, err
	}
	fmt.Printf("Created RBE Client\n")
	client := rexec.Client{
		FileMetadataCache: filemetadata.NewSingleFlightCache(),
		GrpcClient:        rc,
	}

	var ues []*uploadinfo.Entry
	var vis []*command.VirtualInput

	cfgUe := uploadinfo.EntryFromBlob([]byte(dotRunnerContent))
	ues = append(ues, cfgUe)
	vis = append(vis, &command.VirtualInput{
		Path:   ".runner",
		Digest: cfgUe.Digest.String(),
	})

	inputUe := uploadinfo.EntryFromBlob(inputBlob)
	ues = append(ues, inputUe)
	vis = append(vis, &command.VirtualInput{
		Path:   "input.bin",
		Digest: inputUe.Digest.String(),
	})
	fmt.Printf("input digest is %s\n", inputUe.Digest.String())

	er, err := os.MkdirTemp("/output", "rberunner")
	if err != nil {
		return nil, 1, err
	}

	outputs, err := outputs.Find(inputBlob)
	if err != nil {
		return nil, 1, err
	}
	fmt.Printf("outputs are %v\n", outputs)

	cmd := &command.Command{
		Args: []string{
			"bash", "-c", "mv .runner /home/runner/.runner && " +
				"/home/runner/bin/Runner.Worker",
		},
		InputSpec: &command.InputSpec{
			VirtualInputs: vis,
			EnvironmentVariables: map[string]string{
				"RBE_WORKER": "1",
			},
		},
		ExecRoot:    er,
		OutputFiles: []string{
			// "output.bin",
		},
		OutputDirs: []string{
			"actions_outputs",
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
		DownloadOutputs: true,
	}
	oe := outerr.NewStreamOutErr(os.Stdout, os.Stdout)

	if _, _, err := client.GrpcClient.UploadIfMissing(ctx, ues...); err != nil {
		return nil, 1, err
	}

	ec, err := client.NewContext(ctx, cmd, opt, oe)
	if err != nil {
		return nil, 1, err
	}
	ec.ExecuteRemotely()
	if !ec.Result.IsOk() && (ec.Result.ExitCode < 100 || ec.Result.ExitCode > 105) {
		return nil, ec.Result.ExitCode, fmt.Errorf("remote execution failed with exit code %d: %w", ec.Result.ExitCode, ec.Result.Err)
	}
	outFiles, err := ec.GetOutputFileDigests(false)
	if err != nil {
		return nil, 1, err
	}
	for _, k := range slices.Sorted(maps.Keys(outFiles)) {
		if !startsWithAny(k, outputs) {
			continue
		}
		fmt.Printf("Output file: %s, digest: %v\n", k, outFiles[k].String())
	}
	outputBinDg, ok := outFiles["output.bin"]
	if ok {
		outputBinBlob, _, err := rc.ReadBlob(ctx, outputBinDg)
		if err != nil {
			return nil, 1, err
		}
		return outputBinBlob, ec.Result.ExitCode, nil
	}
	return nil, ec.Result.ExitCode, nil
}

func startsWithAny(s string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

func readString(inFd *os.File) ([]byte, error) {
	buf := make([]byte, 4)
	_, err := inFd.Read(buf)
	if err != nil {
		return nil, err
	}
	length := binary.NativeEndian.Uint32(buf)
	buf = make([]byte, length)
	n, err := inFd.Read(buf)
	if err != nil {
		return nil, err
	}
	if n != int(length) {
		return nil, fmt.Errorf("expected %d bytes, got %d", length, n)
	}
	fmt.Printf("begining of blob is %v\n", buf[:10])
	fmt.Printf("end of blob is %v\n", buf[len(buf)-10:])
	fmt.Printf("blob is %s\n", string(buf))
	return buf, nil
}

func parseFd(fsStr string) (*os.File, error) {
	fd, err := strconv.Atoi(fsStr)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), "fd"), nil
}
