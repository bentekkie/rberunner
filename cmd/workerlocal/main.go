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
	"strings"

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
			outBlob, err := runRemote(context.Background(), data)
			if err != nil {
				return 1, err
			}
			if len(outBlob) > 0 {
				fmt.Printf("Got output blob with len %d\n", len(outBlob))
				_, err = outFd.Write(outBlob)
				if err != nil {
					return 1, err
				}
				fmt.Printf("Wrote output blob\n")
			}
			return 0, nil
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
		return cmd.ProcessState.ExitCode(), err
	}
	return cmd.ProcessState.ExitCode(), nil
}


func readEnvFile() error {
	envFileBlob, err := os.ReadFile("/home/runner/.env")
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(envFileBlob), "\n") {
		parts := strings.SplitN(line, "=", 2)
		if len(parts) == 2 {
			os.Setenv(parts[0], parts[1])
		}
	}
	return nil
}

func runRemote(ctx context.Context, inputBlob []byte) ([]byte, error) {
	if err := readEnvFile(); err != nil {
		return nil, err
	}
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
	fmt.Printf("Created RBE Client\n")
	client := rexec.Client{
		FileMetadataCache: filemetadata.NewSingleFlightCache(),
		GrpcClient:        rc,
	}

	var ues []*uploadinfo.Entry
	var vis []*command.VirtualInput

	cfgFilePath := "/home/runner/.runner"
	cfgDg, err := digest.NewFromFile(cfgFilePath)
	if err != nil {
		return nil, err
	}
	cfgUe := uploadinfo.EntryFromFile(cfgDg, cfgFilePath)
	ues = append(ues, cfgUe)
	vis = append(vis, &command.VirtualInput{
		Path:   ".runner",
		Digest: cfgDg.String(),
	})

	credFilePath := "/home/runner/.credentials"
	credDg, err := digest.NewFromFile(credFilePath)
	if err != nil {
		return nil, err
	}
	credUe := uploadinfo.EntryFromFile(credDg, credFilePath)
	ues = append(ues, credUe)
	vis = append(vis, &command.VirtualInput{
		Path:   ".credentials",
		Digest: credDg.String(),
	})

	inputUe := uploadinfo.EntryFromBlob(inputBlob)
	ues = append(ues, inputUe)
	vis = append(vis, &command.VirtualInput{
		Path:   "input.bin",
		Digest: inputUe.Digest.String(),
	})
	fmt.Printf("input digest is %s\n", inputUe.Digest.String())

	er, err := os.MkdirTemp("", "rberunner")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(er)
	cmd := &command.Command{
		Args: []string{
			"bash", "-c", "mv .runner /home/runner/.runner && " +
				"mv .credentials /home/runner/.credentials && " +
				"/home/runner/bin/Runner.Worker",
		},
		InputSpec: &command.InputSpec{
			VirtualInputs: vis,
			EnvironmentVariables: map[string]string{
				"RBE_WORKER": "1",
			},
		},
		ExecRoot: er,
		OutputFiles: []string{
			// "output.bin",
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
	oe := outerr.NewStreamOutErr(os.Stdout, os.Stdout)

	if _, _, err := client.GrpcClient.UploadIfMissing(ctx, ues...); err != nil {
		return nil, err
	}

	ec, err := client.NewContext(ctx, cmd, opt, oe)
	if err != nil {
		return nil, err
	}
	ec.ExecuteRemotely()
	if !ec.Result.IsOk() {
		return nil, fmt.Errorf("remote execution failed: %v", ec.Result.Err)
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
	n, err := inFd.Read(buf)
	if err != nil {
		return nil, err
	}
	if n != int(length) {
		return nil, fmt.Errorf("expected %d bytes, got %d", length, n)
	}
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
