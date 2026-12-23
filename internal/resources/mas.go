package resources

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/dovocode/workstation/internal/ir"
)

var masRowRe = regexp.MustCompile(`^\s*(\d+)\s+.+\s+\(([^()]+)\)\s*$`)

type masAppRow struct {
	id      string
	version string
}

func parseMasRows(output string) ([]masAppRow, error) {
	trimmed := strings.TrimSpace(output)
	if trimmed == "" {
		return nil, nil
	}
	lines := strings.Split(trimmed, "\n")
	rows := make([]masAppRow, 0, len(lines))
	for _, line := range lines {
		m := masRowRe.FindStringSubmatch(line)
		if m == nil {
			return nil, fmt.Errorf("mas returned an unrecognized app row: %s", line)
		}
		rows = append(rows, masAppRow{id: m[1], version: m[2]})
	}
	return rows, nil
}

// InspectMas inspects an exact App Store ID and checks for available updates.
func InspectMas(ctx context.Context, res ir.Resource, runner Runner) (Inspection, error) {
	if res.LockedVersion != "" {
		return Inspection{}, fmt.Errorf("mas does not support version pins")
	}
	var installedRows []masAppRow
	var err error
	qc := QueryCacheFromContext(ctx)
	if qc != nil {
		installedRows, err = qc.MasList(ctx, runner)
	} else {
		var listOut CommandResult
		listOut, err = RequireSuccess(ctx, runner, "mas", []string{"list"}, RunOptions{})
		if err == nil {
			installedRows, err = parseMasRows(listOut.Stdout)
		}
	}
	if err != nil {
		return Inspection{}, err
	}
	var installed *masAppRow
	for i := range installedRows {
		if installedRows[i].id == res.Name {
			installed = &installedRows[i]
			break
		}
	}
	if installed == nil {
		return Inspection{Present: false, Matches: false}, nil
	}
	var outdatedRows []masAppRow
	if qc != nil {
		outdatedRows, err = qc.MasOutdated(ctx, runner)
	} else {
		var outdatedOut CommandResult
		outdatedOut, err = RequireSuccess(ctx, runner, "mas", []string{"outdated"}, RunOptions{})
		if err == nil {
			outdatedRows, err = parseMasRows(outdatedOut.Stdout)
		}
	}
	if err != nil {
		return Inspection{}, err
	}
	isOutdated := false
	for _, row := range outdatedRows {
		if row.id == res.Name {
			isOutdated = true
			break
		}
	}
	return Inspection{Present: true, Matches: !isOutdated, InstalledVersion: installed.version}, nil
}

// PrepareMas prepares an App Store install or upgrade.
func PrepareMas(ctx context.Context, res ir.Resource, runner Runner, before *Inspection) (*PackageCommand, error) {
	var insp Inspection
	if before != nil {
		insp = *before
	} else {
		var err error
		insp, err = InspectMas(ctx, res, runner)
		if err != nil {
			return nil, err
		}
	}
	if insp.Matches {
		return nil, nil
	}
	op := "install"
	if insp.Present {
		op = "upgrade"
	}
	return &PackageCommand{
		Command: "mas",
		Args:    []string{op},
		Targets: []string{res.Name},
	}, nil
}
