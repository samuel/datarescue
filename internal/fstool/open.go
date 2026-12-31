package fstool

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"samuelks.com/datarescue/diskimage"
	"samuelks.com/datarescue/internal/subcmd"
)

// prober is the Accept predicate diskimage.Open takes, asked about one
// candidate offset at a time.
//
// It is one predicate over every driver rather than one diskimage.Open per
// driver. Four opens would read the partition table four times and, worse,
// would let driver order override partition order, so a FAT partition late in
// the table would win over an ext2 partition early in it. Here the first
// offset any driver claims wins, which is the rule diskimage already applies
// with a single-format Accept.
type prober struct {
	drivers []Driver
	hit     Driver
	hint    any
	// damaged is every driver that reported the bytes it needed were never
	// recovered, kept so a detection that finds nothing can say why rather than
	// "no filesystem found".
	damaged []probeFailure
	// unsupported is every volume a driver could name and not read.
	unsupported []probeFailure
}

type probeFailure struct {
	driver Driver
	off    int64
	err    error
}

func (p *prober) accept(r io.ReadSeeker, off, size int64) diskimage.Match {
	spare := false
	for _, d := range p.drivers {
		switch v := d.Probe(r, off, size); v.Kind {
		case Yes:
			p.hit, p.hint = d, v.Hint
			return diskimage.FullMatch
		case Spare:
			spare = true
			// The first one, which is the one diskimage falls back to. A Yes
			// anywhere later replaces it.
			if p.hit == nil {
				p.hit, p.hint = d, v.Hint
			}
		case Damaged:
			p.damaged = append(p.damaged, probeFailure{driver: d, off: off, err: v.Err})
		case Unsupported:
			p.unsupported = append(p.unsupported, probeFailure{driver: d, off: off, err: v.Err})
		case No:
		}
	}
	if spare {
		return diskimage.SpareMatch
	}
	return diskimage.NoMatch
}

// explain is the error for a detection that found no volume to open, saying
// more than cause where a probe learned more, or nil. What the image is known to
// hold outranks what could not be read: a probe that failed for want of a
// structure the format never had says nothing about the medium.
func (p *prober) explain(path string, cause error) error {
	if err := unsupportedWii(path, cause); err != nil {
		return err
	}
	if len(p.unsupported) > 0 {
		u := p.unsupported[0]
		return &unsupportedError{path: path, off: u.off, what: u.err, cause: cause}
	}
	if len(p.damaged) > 0 {
		return p.undecided(path, cause)
	}
	return nil
}

// unsupportedError reports a volume that was recognized and cannot be read. The
// cause is kept so a caller can still reach the diskimage.NotFoundError and the
// rescue map in it.
type unsupportedError struct {
	path        string
	off         int64
	what, cause error
}

func (e *unsupportedError) Error() string {
	if e.off > 0 {
		return fmt.Sprintf("%s: at byte %d: %s", e.path, e.off, e.what)
	}
	return fmt.Sprintf("%s: %s", e.path, e.what)
}

func (e *unsupportedError) Unwrap() []error { return []error{e.what, e.cause} }

// undecided is the error for a detection that failed where a driver could not
// read what it needed. The map explains why the filesystem could not be
// located, so diskimage's own error, which carries it, is kept.
func (p *prober) undecided(path string, err error) error {
	d := p.damaged[0]
	return fmt.Errorf("%s: could not determine whether this is %s: %w: %w", path, d.driver.Name(), d.err, err)
}

// Detect locates the volume and the driver that reads it. force is the -fs
// value, empty to probe.
//
// The image is opened once. On failure the returned image is nil, but a
// diskimage.NotFoundError carries the map, so a caller can still report what
// the image lost, which matters most on the damaged images this tool is for.
func Detect(path string, cf *CommonFlags, drivers []Driver) (Driver, *diskimage.Image, any, error) {
	if err := cf.Validate(path); err != nil {
		return nil, nil, nil, subcmd.Usage(err)
	}

	if cf.FS != "" {
		d := driverNamed(drivers, cf.FS)
		if d == nil {
			return nil, nil, nil, subcmd.Usage(fmt.Errorf("-fs %q: unknown filesystem; %s", cf.FS, formatList(drivers)))
		}
		opts := cf.options()
		p := &prober{drivers: []Driver{d}}
		// With an offset or partition given, the operator has said where the
		// volume is and the probe could only disagree. Without one, the probe
		// locates the volume, narrowed to the partition types this format uses.
		if cf.Offset < 0 && cf.Partition == 0 {
			opts.Accept = p.accept
			opts.PartitionMatches = d.PartitionMatches
			if m, ok := d.(APMMatcher); ok {
				opts.APMPartitionMatches = m.APMPartitionMatches
			}
		}
		im, err := diskimage.Open(path, opts)
		if err != nil {
			if perr := p.explain(path, err); perr != nil {
				return d, nil, nil, perr
			}
			if errors.Is(err, diskimage.ErrNotFound) {
				// -fs specified the format, so say that this image does not
				// hold one rather than repeating diskimage's generic answer.
				return d, nil, nil, fmt.Errorf("%s: no %s volume at offset 0 or in the partition table: %w",
					path, d.Name(), err)
			}
			return d, nil, nil, wrapOpen(path, err)
		}
		return d, im, p.hint, nil
	}

	p := &prober{drivers: drivers}
	opts := cf.options()
	if cf.Offset < 0 && cf.Partition == 0 {
		opts.Accept = p.accept
		// No PartitionMatches: across every driver it would be "every used
		// partition", and with every driver probing, the probe decides rather
		// than the type byte.
	}
	im, err := diskimage.Open(path, opts)
	if err != nil {
		if perr := p.explain(path, err); perr != nil {
			return nil, nil, nil, perr
		}
		// No driver claimed any offset diskimage offered. That is the probe's
		// answer, not diskimage's, so say what the operator can do about it and
		// keep the underlying error so a caller can still reach the map.
		if errors.Is(err, diskimage.ErrNotFound) {
			return nil, nil, nil, fmt.Errorf("%s: %w; %s", path, err, hint(drivers))
		}
		return nil, nil, nil, wrapOpen(path, err)
	}
	// An explicit -offset or -partition skips the probe, so nothing has
	// identified the format yet. Ask the drivers about the given offset.
	if p.hit == nil && p.accept(im.Reader, im.Offset, im.Size-im.Offset) == diskimage.NoMatch {
		source := im.Source
		// Nothing at the offset the operator named. The synthesized
		// NotFoundError keeps the map reachable, as the same failure from
		// diskimage.Open would.
		cause := &diskimage.NotFoundError{
			MapPath: im.MapPath,
			Blocks:  im.Blocks,
			Size:    im.Size,
			Issues:  im.Issues,
			Err:     fmt.Errorf("%w: no filesystem at %s", diskimage.ErrNotFound, source),
		}
		im.Close() //nolint:errcheck // read-only
		if perr := p.explain(path, cause); perr != nil {
			return nil, nil, nil, perr
		}
		return nil, nil, nil, fmt.Errorf("%s: no %s volume at %s; %s",
			path, orList(driverNames(drivers)), source, hint(drivers))
	}
	return p.hit, im, p.hint, nil
}

// wrapOpen turns diskimage's failures into the tool's. A partition number the
// table does not hold is the operator asking for something that is not there,
// which is a usage error however late it is noticed. Everything else is a
// problem with the image.
func wrapOpen(path string, err error) error {
	switch {
	case errors.Is(err, diskimage.ErrNoSuchPartition), errors.Is(err, diskimage.ErrOffsetPastEnd):
		return subcmd.Usage(err)
	case errors.Is(err, diskimage.ErrNotFound):
		return fmt.Errorf("%s: %w", path, err)
	}
	return err
}

// hint adds a line to "nothing found" that the operator can act on. A probe
// that finds nothing on a damaged image is common and recoverable, so the
// message lists the flags that help.
func hint(drivers []Driver) string {
	return fmt.Sprintf("-fs %s names a format outright, and -offset or -partition says where to look",
		Formats(drivers))
}

func driverNamed(drivers []Driver, name string) Driver {
	for _, d := range drivers {
		if d.Name() == name {
			return d
		}
	}
	return nil
}

func driverNames(drivers []Driver) []string {
	names := make([]string, len(drivers))
	for i, d := range drivers {
		names[i] = d.Summary()
	}
	return names
}

// Formats is the -fs help text: the driver names, in the order they are tried.
func Formats(drivers []Driver) string {
	names := make([]string, len(drivers))
	for i, d := range drivers {
		names[i] = d.Name()
	}
	return strings.Join(names, "|")
}

func formatList(drivers []Driver) string {
	return "known filesystems are " + Formats(drivers)
}

func orList(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	}
	return strings.Join(items[:len(items)-1], ", ") + " or " + items[len(items)-1]
}

// Context is what a subcommand is handed once the volume is open.
type Context struct {
	Driver Driver
	Volume Volume
	Image  *diskimage.Image
	// Path is the image path as the operator gave it, for messages.
	Path string
	// Args are the positional arguments after the image.
	Args  []string
	Flags *FlagSet
	// Tool and Command identify the run, for message prefixes.
	Tool, Command string
	// Opening is what the volume noticed while it was opened. A command that
	// judges the medium counts it with its own findings.
	Opening []Diagnostic

	// drivers and common are what the volume was detected with.
	drivers []Driver
	common  *CommonFlags
}

// printOpening writes what opening the volume noticed to stderr, for a command
// that does not put it in a report of its own.
func (c *Context) printOpening() {
	for _, d := range c.Opening {
		c.Errorf("%s", d)
	}
}

// Errorf prints one operator-facing message, prefixed the way every tool here
// prefixes them.
func (c *Context) Errorf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "%s %s: %s\n", c.Tool, c.Command, fmt.Sprintf(format, args...)) //nolint:errcheck // stderr
}

// Command is one of the tool's subcommands, written once over the driver
// interface.
type Command struct {
	Name    string
	Usage   string
	Summary string
	// MinArgs and MaxArgs bound the positional arguments after the subcommand,
	// the image included. MaxArgs below zero means no upper bound.
	MinArgs, MaxArgs int
	// Setup registers the subcommand's own flags.
	Setup func(*FlagSet)
	Run   func(*Context) int
}

// Dispatch turns a Command into the function subcmd.Run takes, wrapping it in
// the preamble every subcommand shares: parse, validate, detect, reject a flag
// that cannot apply, open, drain what opening noticed, run.
func Dispatch(tool string, cmd Command, drivers func() []Driver) func([]string) int {
	return func(args []string) int {
		ds := drivers()
		fset := NewFlagSet(cmd.Name)
		var cf CommonFlags
		cf.Register(fset, Formats(ds))
		if cmd.Setup != nil {
			cmd.Setup(fset)
		}
		for _, d := range ds {
			fset.Own(d.Name(), d.Flags)
		}
		fset.Usage = func() {
			fmt.Fprintf(os.Stderr, "Usage: %s %s [flags] %s\n", tool, cmd.Name, cmd.Usage) //nolint:errcheck // usage
			fset.PrintDefaultsGrouped(os.Stderr)
		}
		_ = fset.Parse(args)
		if fset.NArg() < cmd.MinArgs || (cmd.MaxArgs >= 0 && fset.NArg() > cmd.MaxArgs) {
			fset.Usage()
			return subcmd.ExitUsage
		}

		for _, d := range ds {
			v, ok := d.(FlagValidator)
			if !ok {
				continue
			}
			if err := v.ValidateFlags(); err != nil {
				fmt.Fprintf(os.Stderr, "%s %s: %s\n", tool, cmd.Name, err) //nolint:errcheck // stderr
				return subcmd.ExitUsage
			}
		}

		path := fset.Arg(0)
		drv, im, hint, err := Detect(path, &cf, ds)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s %s: %s\n", tool, cmd.Name, err) //nolint:errcheck // stderr
			// The map explains why a volume could not be located, so it is
			// still reported. This is the case the map exists for.
			if nf, ok := errors.AsType[*diskimage.NotFoundError](err); ok {
				for _, is := range nf.Issues {
					fmt.Fprintf(os.Stderr, "%s %s: %s\n", tool, cmd.Name, is.Text) //nolint:errcheck // stderr
				}
				if nf.MapPath != "" {
					printMapInfo(os.Stderr, nf.MapPath, nf.Blocks, 0, nf.Size, "")
				}
			}
			return subcmd.ExitFor(err)
		}
		defer im.Close() //nolint:errcheck // read-only

		// A flag belonging to another format is refused before the volume is
		// opened, so nothing is half-honored.
		if err := fset.Check(drv.Name(), path, drv.Summary()); err != nil {
			fmt.Fprintf(os.Stderr, "%s %s: %s\n", tool, cmd.Name, err) //nolint:errcheck // stderr
			return subcmd.ExitFor(err)
		}

		vol, err := drv.Open(im, hint)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s %s: opening %s at %s: %s\n", tool, cmd.Name, drv.Name(), im.Source, err) //nolint:errcheck // stderr
			return subcmd.ExitFor(err)
		}
		defer vol.Close() //nolint:errcheck // read-only

		c := &Context{
			Driver: drv, Volume: vol, Image: im, Path: path,
			Args: fset.Args()[1:], Flags: fset, Tool: tool, Command: cmd.Name,
			drivers: ds, common: &cf,
		}
		// Drained here rather than at the first read: Diagnostics clears the
		// list, and one left pending would be reported against whichever file
		// is read next.
		for _, is := range im.Issues {
			c.Opening = append(c.Opening, Diagnostic{Kind: "partition table", Damage: is.Damage, Text: is.Text})
		}
		c.Opening = append(c.Opening, vol.Diagnostics()...)
		return cmd.Run(c)
	}
}
