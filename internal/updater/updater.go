package updater

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/alexzouiten/ovh-ddns/internal/config"
	"github.com/alexzouiten/ovh-ddns/internal/fetcher"
	"github.com/alexzouiten/ovh-ddns/internal/model"
	"github.com/alexzouiten/ovh-ddns/internal/ovh"
	"golang.org/x/sync/errgroup"
)

type Updater struct {
	cfg     config.Config
	fetcher *fetcher.Fetcher
	ovh     *ovh.Ovh

	previousIps *model.Ips
}

type zone map[model.RecordType]*model.Record

func New(f *fetcher.Fetcher, o *ovh.Ovh, cfg config.Config) *Updater {
	return &Updater{
		fetcher: f,
		ovh:     o,
		cfg:     cfg,
	}
}

// Run performs an update, then starts a ticker for next periodic updates.
func (u *Updater) Run(ctx context.Context) {
	ticker := time.NewTicker(u.cfg.Interval)
	defer ticker.Stop()

	for {
		u.runOnce(ctx)

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (u *Updater) runOnce(parentCtx context.Context) {
	ctx, cancel := context.WithTimeout(parentCtx, u.cfg.Timeout)
	defer cancel()

	slog.Debug("starting dns update")
	slog.Debug("fetching current public IPs")
	currentIps, err := u.fetcher.FetchIps(ctx, u.cfg.IpProvider)
	if err != nil {
		slog.Error("error during IP fetch", "error", err)
		return
	}
	slog.Debug("current public IPs", "v4", currentIps.V4, "v6", currentIps.V6)

	if u.previousIps != nil && currentIps.Equal(*u.previousIps) {
		slog.Debug("public IPs have not changed, skipping dns update")
		return
	}

	slog.Debug("updating each record from config")

	haveZonesChanged := make([]bool, len(u.cfg.Records))

	eg, egCtx := errgroup.WithContext(ctx)
	for i, recordCfg := range u.cfg.Records {
		eg.Go(func() error {
			zoneChanged, err := u.updateRecords(egCtx, currentIps, recordCfg)
			haveZonesChanged[i] = zoneChanged
			return err
		})
	}
	if err := eg.Wait(); err != nil {
		slog.Error("error during dns update", "error", err)
		return
	}

	changedZones := collectChangedZones(u.cfg.Records, haveZonesChanged)
	if len(changedZones) == 0 {
		slog.Debug("no change was made, no zone to refresh")
	} else {
		slog.Debug(fmt.Sprintf("refreshing %d zones", len(changedZones)), "zones", strings.Join(changedZones, ", "))

		eg, egCtx = errgroup.WithContext(ctx)
		for _, zoneToRefresh := range changedZones {
			eg.Go(func() error {
				return u.ovh.Refresh(egCtx, zoneToRefresh)
			})
		}
		if err := eg.Wait(); err != nil {
			slog.Error("error during zone refresh", "error", err)
		}
	}

	u.previousIps = &currentIps
}

// updateRecords returns a boolean telling whether the record's zone was changed.
func (u *Updater) updateRecords(ctx context.Context, ips model.Ips, recordCfg config.Record) (bool, error) {
	slog.Debug("updating record", "zone", recordCfg.Zone, "subdomain", recordCfg.Subdomain, "types", recordCfg.Types)

	if ips.V4 == nil && slices.Contains(recordCfg.Types, model.RecordA) {
		return false, ErrNoV4Address
	}
	if ips.V6 == nil && slices.Contains(recordCfg.Types, model.RecordAAAA) {
		return false, ErrNoV6Address
	}

	currentRecords, err := u.getCurrentRecord(ctx, recordCfg)
	if err != nil {
		return false, err
	}

	slog.Debug(
		"current records",
		"zone", recordCfg.Zone,
		"subdomain", recordCfg.Subdomain,
		"A", currentRecords[model.RecordA],
		"AAAA", currentRecords[model.RecordAAAA],
	)

	zoneChanged := false

	eg, egCtx := errgroup.WithContext(ctx)
	for recordType, record := range currentRecords {
		eg.Go(func() error {
			ip := ips.ForRecordType(recordType)

			if record == nil {
				zoneChanged = true
				return u.createRecord(egCtx, ip, recordType, recordCfg)
			}

			if record.Target.Equal(ip) {
				slog.Debug("up to date record, skipping update", "zone", record.Zone, "type", recordType)
				return nil
			}

			zoneChanged = true
			return u.updateRecord(egCtx, ip, *record)
		})
	}

	return zoneChanged, eg.Wait()
}

func (u *Updater) getCurrentRecord(ctx context.Context, recordCfg config.Record) (zone, error) {
	records := make([]*model.Record, len(recordCfg.Types))

	eg, egCtx := errgroup.WithContext(ctx)
	for i, recordType := range recordCfg.Types {
		eg.Go(func() error {
			record, err := u.ovh.GetRecord(egCtx, recordCfg.Zone, recordType, recordCfg.Subdomain)
			if err != nil {
				return err
			}
			records[i] = record
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return nil, err
	}

	ret := make(zone)
	for i, record := range records {
		if record == nil {
			ret[recordCfg.Types[i]] = record
		}
		ret[record.Type] = record
	}

	return ret, nil
}

func (u *Updater) createRecord(ctx context.Context, ip net.IP, recordType model.RecordType, recordCfg config.Record) error {
	record := model.Record{
		Type:      recordType,
		SubDomain: recordCfg.Subdomain,
		Target:    ip,
		Ttl:       recordCfg.Ttl,
	}

	if _, err := u.ovh.PostRecord(ctx, record); err != nil {
		return err
	}

	return nil
}

func (u *Updater) updateRecord(ctx context.Context, ip net.IP, record model.Record) error {
	record.Target = ip

	if err := u.ovh.PutRecord(ctx, record); err != nil {
		return err
	}

	return nil
}

func collectChangedZones(records []config.Record, haveZonesChanged []bool) []string {
	var changedZones []string
	for i, c := range haveZonesChanged {
		if c {
			changedZones = append(changedZones, records[i].Zone)
		}
	}

	slices.Sort(changedZones)
	changedZones = slices.Compact(changedZones)

	return changedZones
}
