package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/model"
)

func (a *app) cmdVolume(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errUsage("usage: compute volume <list|create|get|resize|delete|snapshot|attach|detach>")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list", "ls":
		return a.cmdVolumeList(ctx, rest)
	case "create":
		return a.cmdVolumeCreate(ctx, rest)
	case "get", "inspect":
		return a.cmdVolumeGet(ctx, rest)
	case "resize":
		return a.cmdVolumeResize(ctx, rest)
	case "delete", "rm":
		return a.cmdVolumeDelete(ctx, rest)
	case "snapshot", "snap":
		return a.cmdVolumeSnapshot(ctx, rest)
	case "attach":
		return a.cmdVolumeAttach(ctx, rest)
	case "detach":
		return a.cmdVolumeDetach(ctx, rest)
	default:
		return errUsage("unknown volume subcommand: " + sub)
	}
}

func (a *app) cmdVolumeList(ctx context.Context, args []string) error {
	fs := a.newFlagSet("volume list")
	if err := fs.Parse(args); err != nil {
		return err
	}
	c, err := a.ensureClient()
	if err != nil {
		return err
	}
	list, err := c.ListVolumes(ctx)
	if err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(list)
	}
	tw := a.newTabWriter()
	fmt.Fprintln(tw, "ID\tNAME\tSIZE_MB\tCLASS\tPHASE\tNODE")
	for _, v := range list.Items {
		nodeID := "-"
		if v.Binding != nil && v.Binding.NodeID != "" {
			nodeID = v.Binding.NodeID
		}
		fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\t%s\n",
			v.ID, v.Name, v.Spec.SizeMB, v.Spec.StorageClass, v.Status.Phase, nodeID)
	}
	return tw.Flush()
}

func (a *app) cmdVolumeCreate(ctx context.Context, args []string) error {
	fs := a.newFlagSet("volume create")
	name := fs.String("name", "", "Volume name")
	sizeMB := fs.Int64("size-mb", 1024, "Volume size in MB")
	storageClass := fs.String("storage-class", "", "Storage class")
	nodeAffinity := fs.String("node", "", "Preferred node ID")
	readOnly := fs.Bool("read-only", false, "Read-only volume")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*name) == "" {
		return errUsage("--name is required")
	}
	c, err := a.ensureClient()
	if err != nil {
		return err
	}
	vol, err := c.CreateVolume(ctx, api.CreateVolumeRequest{
		Name: strings.TrimSpace(*name),
		Spec: model.VolumeSpec{
			SizeMB:       *sizeMB,
			StorageClass: strings.TrimSpace(*storageClass),
			NodeAffinity: strings.TrimSpace(*nodeAffinity),
			ReadOnly:     *readOnly,
		},
	})
	if err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(vol)
	}
	fmt.Fprintf(a.stdout, "%s\t%s\t%dMB\n", vol.ID, vol.Name, vol.Spec.SizeMB)
	return nil
}

func (a *app) cmdVolumeGet(ctx context.Context, args []string) error {
	id, rest, err := requireArg(args, "volume-id")
	if err != nil {
		return err
	}
	fs := a.newFlagSet("volume get")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	c, err := a.ensureClient()
	if err != nil {
		return err
	}
	vol, err := c.GetVolume(ctx, id)
	if err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(vol)
	}
	tw := a.newTabWriter()
	fmt.Fprintf(tw, "ID\t%s\n", vol.ID)
	fmt.Fprintf(tw, "NAME\t%s\n", vol.Name)
	fmt.Fprintf(tw, "SIZE_MB\t%d\n", vol.Spec.SizeMB)
	fmt.Fprintf(tw, "CLASS\t%s\n", vol.Spec.StorageClass)
	fmt.Fprintf(tw, "PHASE\t%s\n", vol.Status.Phase)
	if vol.Binding != nil {
		fmt.Fprintf(tw, "NODE\t%s\n", vol.Binding.NodeID)
	}
	return tw.Flush()
}

func (a *app) cmdVolumeResize(ctx context.Context, args []string) error {
	id, rest, err := requireArg(args, "volume-id")
	if err != nil {
		return err
	}
	fs := a.newFlagSet("volume resize")
	sizeMB := fs.Int64("size-mb", 0, "New volume size in MB")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	if *sizeMB <= 0 {
		return errUsage("--size-mb must be positive")
	}
	c, err := a.ensureClient()
	if err != nil {
		return err
	}
	vol, err := c.ResizeVolume(ctx, id, api.ResizeVolumeRequest{SizeMB: *sizeMB})
	if err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(vol)
	}
	fmt.Fprintf(a.stdout, "resize %s: %dMB\n", vol.ID, vol.Spec.SizeMB)
	return nil
}

func (a *app) cmdVolumeDelete(ctx context.Context, args []string) error {
	id, rest, err := requireArg(args, "volume-id")
	if err != nil {
		return err
	}
	fs := a.newFlagSet("volume delete")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	c, err := a.ensureClient()
	if err != nil {
		return err
	}
	res, err := c.DeleteVolume(ctx, id)
	if err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(res)
	}
	fmt.Fprintf(a.stdout, "delete %s: ok=%t\n", id, res.OK)
	return nil
}

func (a *app) cmdVolumeSnapshot(ctx context.Context, args []string) error {
	id, rest, err := requireArg(args, "volume-id")
	if err != nil {
		return err
	}
	fs := a.newFlagSet("volume snapshot")
	name := fs.String("name", "", "Snapshot name")
	desc := fs.String("description", "", "Snapshot description")
	listOnly := fs.Bool("list", false, "List snapshots instead of creating one")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	c, err := a.ensureClient()
	if err != nil {
		return err
	}
	if *listOnly {
		list, err := c.ListVolumeSnapshots(ctx, id)
		if err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(list)
		}
		tw := a.newTabWriter()
		fmt.Fprintln(tw, "ID\tNAME\tSIZE_MB\tPHASE")
		for _, s := range list.Items {
			fmt.Fprintf(tw, "%s\t%s\t%d\t%s\n", s.ID, s.Name, s.Status.SizeMB, s.Status.Phase)
		}
		return tw.Flush()
	}
	if strings.TrimSpace(*name) == "" {
		return errUsage("--name is required (or pass --list)")
	}
	snap, err := c.CreateVolumeSnapshot(ctx, id, api.CreateVolumeSnapshotRequest{
		Name:        strings.TrimSpace(*name),
		VolumeID:    id,
		Description: *desc,
	})
	if err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(snap)
	}
	fmt.Fprintf(a.stdout, "%s\t%s\t%s\n", snap.ID, snap.Name, snap.Status.Phase)
	return nil
}

func (a *app) cmdVolumeAttach(ctx context.Context, args []string) error {
	id, rest, err := requireArg(args, "volume-id")
	if err != nil {
		return err
	}
	fs := a.newFlagSet("volume attach")
	sandboxID := fs.String("sandbox", "", "Sandbox ID")
	mountPath := fs.String("mount", "/mnt/data", "Mount path inside sandbox")
	readOnly := fs.Bool("read-only", false, "Mount read-only")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	if strings.TrimSpace(*sandboxID) == "" {
		return errUsage("--sandbox is required")
	}
	c, err := a.ensureClient()
	if err != nil {
		return err
	}
	att, err := c.AttachVolume(ctx, id, api.AttachVolumeRequest{
		VolumeID:  id,
		SandboxID: strings.TrimSpace(*sandboxID),
		MountPath: strings.TrimSpace(*mountPath),
		ReadOnly:  *readOnly,
	})
	if err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(att)
	}
	fmt.Fprintf(a.stdout, "attach %s -> %s (%s)\n", id, att.Spec.SandboxID, att.Spec.MountPath)
	return nil
}

func (a *app) cmdVolumeDetach(ctx context.Context, args []string) error {
	id, rest, err := requireArg(args, "volume-id")
	if err != nil {
		return err
	}
	fs := a.newFlagSet("volume detach")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	c, err := a.ensureClient()
	if err != nil {
		return err
	}
	res, err := c.DetachVolume(ctx, id)
	if err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(res)
	}
	fmt.Fprintf(a.stdout, "detach %s: ok=%t\n", id, res.OK)
	return nil
}
