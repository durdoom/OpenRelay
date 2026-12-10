//go:build windows

// Windows service plumbing for the agent: when the SCM launches the
// agent (New-Service/binPath in the deploy command), the process must
// talk the service control protocol or the start request times out and
// the process is killed (error 1053). svc.IsWindowsService detects the
// launch context; Execute bridges SCM stop/shutdown into ctx cancel.
package main

import (
	"context"

	"golang.org/x/sys/windows/svc"
)

const serviceName = "OpenRelayAgent"

// runningAsService reports whether the process was started by the
// Windows service control manager.
func runningAsService() bool {
	is, err := svc.IsWindowsService()
	return err == nil && is
}

// runAsService runs the supervisor under the SCM: it keeps one child
// agent process alive, placed in the interactive console session when a
// user is logged on. Agent failures surface as a non-zero service exit
// code only when the supervisor itself cannot continue; details are in
// <state>/agent.log (children) and <state>/service.log (supervisor).
func runAsService(supervise func(ctx context.Context) error) error {
	return svc.Run(serviceName, &agentService{run: supervise})
}

type agentService struct {
	run func(ctx context.Context) error
}

func (s *agentService) Execute(_ []string, req <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	const accepts = svc.AcceptStop | svc.AcceptShutdown
	status <- svc.Status{State: svc.StartPending}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.run(ctx) }()
	status <- svc.Status{State: svc.Running, Accepts: accepts}

	for {
		select {
		case c := <-req:
			switch c.Cmd {
			case svc.Interrogate:
				status <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				status <- svc.Status{State: svc.StopPending}
				cancel()
				if err := <-done; err != nil {
					return false, 1
				}
				return false, 0
			}
		case err := <-done:
			// The supervisor exited on its own: treat as service stop.
			cancel()
			if err != nil {
				return false, 1
			}
			return false, 0
		}
	}
}
