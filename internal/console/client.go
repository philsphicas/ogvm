package console

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

type consoleFD struct {
	fd, flags int
}

func nonblockingConsoleFD(fd int) (consoleFD, error) {
	duplicate, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return consoleFD{}, err
	}
	flags, err := unix.FcntlInt(uintptr(duplicate), unix.F_GETFL, 0)
	if err == nil {
		_, err = unix.FcntlInt(uintptr(duplicate), unix.F_SETFL, flags|unix.O_NONBLOCK)
	}
	if err != nil {
		_ = unix.Close(duplicate)
		return consoleFD{}, err
	}
	return consoleFD{duplicate, flags}, nil
}

func (fd consoleFD) restore() error {
	// Duplicates share status flags with stdio; restore before closing ours.
	_, err := unix.FcntlInt(uintptr(fd.fd), unix.F_SETFL, fd.flags)
	return errors.Join(err, unix.Close(fd.fd))
}

// Attach relays between the terminal (input and output) and the console
// socket connection until the user types Ctrl+], either side closes, or ctx
// ends. A terminal input is put in raw mode meanwhile.
func Attach(ctx context.Context, connection *os.File, input, output int) (err error) {
	var fds []consoleFD
	defer func() {
		for i := len(fds) - 1; i >= 0; i-- {
			if restoreErr := fds[i].restore(); restoreErr != nil {
				err = errors.Join(err, fmt.Errorf("restore console descriptor: %w", restoreErr))
			}
		}
	}()
	for _, fd := range []int{input, output, int(connection.Fd())} {
		duplicate, err := nonblockingConsoleFD(fd)
		if err != nil {
			return fmt.Errorf("prepare console I/O: %w", err)
		}
		fds = append(fds, duplicate)
	}
	terminal := term.IsTerminal(input)
	if terminal {
		state, rawErr := term.MakeRaw(input)
		if rawErr != nil {
			return fmt.Errorf("set console terminal mode: %w", rawErr)
		}
		defer func() {
			if restoreErr := term.Restore(input, state); restoreErr != nil {
				err = errors.Join(err, fmt.Errorf("restore terminal mode: %w", restoreErr))
			}
		}()
	}
	return relayConsole(ctx, fds[0].fd, fds[1].fd, fds[2].fd, terminal)
}

func retryConsoleIO(err error) bool {
	return errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EINTR)
}

func relayConsole(ctx context.Context, input, output, socket int, terminal bool) error {
	var inputBuffer, outputBuffer [4096]byte
	var toGuest, toTerminal []byte
	// closing: the peer stopped taking input (such as after telling a
	// second client the console is busy); its output is read to the end.
	inputDone, peerDone, closing := false, false, false
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if (inputDone && !closing || peerDone) && len(toGuest) == 0 && len(toTerminal) == 0 {
			return nil
		}
		poll := []unix.PollFd{{Fd: -1}, {Fd: -1}, {Fd: -1}}
		if !inputDone && !peerDone && len(toGuest) == 0 {
			poll[0] = unix.PollFd{Fd: int32(input), Events: unix.POLLIN}
		}
		if (!inputDone || closing) && !peerDone && len(toTerminal) == 0 {
			poll[1] = unix.PollFd{Fd: int32(socket), Events: unix.POLLIN}
		}
		if !peerDone && len(toGuest) > 0 {
			poll[1].Fd = int32(socket)
			poll[1].Events |= unix.POLLOUT
		}
		if len(toTerminal) > 0 {
			poll[2] = unix.PollFd{Fd: int32(output), Events: unix.POLLOUT}
		}
		if _, err := unix.Poll(poll, 50); err != nil && !errors.Is(err, unix.EINTR) {
			return fmt.Errorf("poll console: %w", err)
		}
		for _, fd := range poll {
			if fd.Revents&unix.POLLNVAL != 0 {
				return errors.New("console descriptor became invalid")
			}
		}
		if poll[0].Revents&(unix.POLLIN|unix.POLLHUP|unix.POLLERR) != 0 {
			n, err := unix.Read(input, inputBuffer[:])
			if err != nil && !retryConsoleIO(err) && (!terminal || !errors.Is(err, unix.EIO)) {
				return fmt.Errorf("read console input: %w", err)
			}
			if n > 0 {
				toGuest = inputBuffer[:n]
				if bytes.IndexByte(toGuest, 0x1d) >= 0 {
					// Explicit detach cancels queued I/O; EOF still drains normally.
					return nil
				}
			} else if err == nil || (terminal && errors.Is(err, unix.EIO)) {
				inputDone = true
			}
		}
		if poll[1].Events&unix.POLLIN != 0 && poll[1].Revents&(unix.POLLIN|unix.POLLHUP|unix.POLLERR) != 0 {
			n, _, err := unix.Recvfrom(socket, outputBuffer[:], unix.MSG_DONTWAIT)
			if err != nil && !retryConsoleIO(err) && !errors.Is(err, unix.ECONNRESET) {
				return fmt.Errorf("read serial console: %w", err)
			}
			if n > 0 {
				toTerminal = outputBuffer[:n]
			} else if err == nil || errors.Is(err, unix.ECONNRESET) {
				peerDone = true
				toGuest = nil
			}
		}
		if len(toGuest) > 0 && poll[1].Revents&unix.POLLOUT != 0 {
			n, err := unix.SendmsgN(socket, toGuest, nil, nil, unix.MSG_DONTWAIT|unix.MSG_NOSIGNAL)
			if errors.Is(err, unix.EPIPE) || errors.Is(err, unix.ECONNRESET) {
				toGuest, inputDone, closing = nil, true, true
				continue
			}
			if err != nil && !retryConsoleIO(err) {
				return fmt.Errorf("write serial console: %w", err)
			}
			if n > 0 {
				toGuest = toGuest[n:]
			}
		}
		if len(toTerminal) > 0 && poll[2].Revents&(unix.POLLOUT|unix.POLLHUP|unix.POLLERR) != 0 {
			n, err := unix.Write(output, toTerminal)
			if err != nil && !retryConsoleIO(err) {
				return fmt.Errorf("write console output: %w", err)
			}
			if n > 0 {
				toTerminal = toTerminal[n:]
			}
		}
	}
}
