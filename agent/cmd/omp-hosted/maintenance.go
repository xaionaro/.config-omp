package main

import (
	"context"
	"os"
)

// Maintainer is the one owner of a hosted session's lifecycle: which generation runs, whether terminal ingress is
// open, and every maintenance step from oversize detection to the successor.
//
// Example: code, err := Maintainer{Host: h, Term: t, Control: c, Extension: ext}.Run(ctx).
type Maintainer struct {
	Host      Host
	Term      *Terminal
	Control   *Control
	Extension string
}

// Run starts the first generation with the user's arguments and returns its exit status once it exits on its own.
//
// Example: code, err := m.Run(ctx).
func (m Maintainer) Run(ctx context.Context) (int, error) {
	g, err := m.start(ctx, 1, m.Host.Args)
	if err != nil {
		return 1, err
	}
	m.Term.Open(g.PTY)
	<-g.Exited()
	m.Term.Seal()
	err = g.Settle(ctx, settleGrace)
	return g.ExitCode(), joinClose(err, g)
}

// start starts generation number with args in the hosted store, with the extension and the control socket.
//
// Example: g, err := m.start(ctx, 2, []string{"--restore", path}).
func (m Maintainer) start(
	ctx context.Context,
	number int,
	args []string,
) (*Generation, error) {
	return StartGeneration(ctx, GenerationSpec{
		Number: number,
		Binary: m.Host.Stock,
		Args:   m.Host.generationArgs(m.Extension, args),
		Env:    append(os.Environ(), controlEnv+"="+m.Control.Path),
		Size:   m.Term.Size(),
	}, m.Term.Output())
}

// joinClose closes g and returns err, or the close failure when err is nil.
//
// Example: return code, joinClose(err, g).
func joinClose(
	err error,
	g *Generation,
) error {
	if closeErr := g.Close(); err == nil {
		return closeErr
	}
	return err
}
