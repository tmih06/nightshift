package egress

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"time"
)

// Devin has no REST quota API its CLI uses: the CLI asks the Windsurf-derived
// SeatManagementService over Connect RPC with protobuf bodies, so the fetcher
// does the same. Requests carry the credential in the metadata message (field
// 1, inner field 3) and the Authorization header, as the CLI sends them; the
// server answers 400 to anything thinner. Responses are parsed off the wire
// format without a schema: the fields below were read out of CLI 3000.15.14's
// own GetUserStatus traffic.
const (
	devinUserStatusURL  = "https://server.codeium.com/exa.seat_management_pb.SeatManagementService/GetUserStatus"
	devinCliModelsURL   = "https://server.codeium.com/exa.api_server_pb.ApiServerService/GetCliModelConfigs"
	devinClientVersion  = "3000.15.14"
	connectProtocolV1   = "1"
	devinQuotaMediaType = "application/proto"
)

// devinRequest is the GetUserStatus or GetCliModelConfigs body: one metadata
// message shaped as the CLI shapes it, since the server rejects less.
func devinRequest(key string) []byte {
	meta := make([]byte, 0, 64+len(key))
	meta = append(meta, protoString(1, "chisel")...)
	meta = append(meta, protoString(2, devinClientVersion)...)
	meta = append(meta, protoString(3, key)...)
	meta = append(meta, protoString(4, "en")...)
	meta = append(meta, protoString(5, "linux")...)
	meta = append(meta, protoString(7, devinClientVersion)...)
	meta = append(meta, protoString(12, "chisel")...)
	return protoBytes(1, meta)
}

func protoString(num uint64, s string) []byte {
	return protoBytes(num, []byte(s))
}

func protoBytes(num uint64, payload []byte) []byte {
	out := binary.AppendUvarint(nil, num<<3|2)
	out = appendVarintLen(out, len(payload))
	return append(out, payload...)
}

// protoFields walks one level of a protobuf message off the wire, yielding
// each varint (wire 0) or length-delimited (wire 2) field; fixed-width fields
// are skipped. Nested messages arrive as payloads the caller walks again.
func protoFields(msg []byte, fn func(num uint64, scalar uint64, payload []byte) bool) {
	for i := 0; i < len(msg); {
		tag, n := binary.Uvarint(msg[i:])
		if n <= 0 {
			return
		}
		i += n
		step, scalar, payload, ok := protoValue(msg[i:], tag&7)
		if !ok {
			return
		}
		i += step
		if wt := tag & 7; (wt == 0 || wt == 2) && !fn(tag>>3, scalar, payload) {
			return
		}
	}
}

// protoValue reads the value of one field whose wire type is at the start of
// b, returning its length, its scalar or payload, and whether it parsed.
func protoValue(b []byte, wt uint64) (step int, scalar uint64, payload []byte, ok bool) {
	switch wt {
	case 0:
		v, m := binary.Uvarint(b)
		if m <= 0 {
			return 0, 0, nil, false
		}
		return m, v, nil, true
	case 2:
		p, used, lenok := lengthDelimited(b)
		if !lenok {
			return 0, 0, nil, false
		}
		return used, 0, p, true
	}
	size, sizeok := scalarSize(b, wt)
	return size, 0, nil, sizeok
}

// protoNested is the first length-delimited field num as a message.
func protoNested(msg []byte, num uint64) []byte {
	var out []byte
	protoFields(msg, func(n uint64, _ uint64, payload []byte) bool {
		if n == num && payload != nil && out == nil {
			out = payload
		}
		return true
	})
	return out
}

// protoStringAt is the first length-delimited field num as a string.
func protoStringAt(msg []byte, num uint64) string {
	if p := protoNested(msg, num); p != nil {
		return string(p)
	}
	return ""
}

func protoScalarAt(msg []byte, num uint64) (uint64, bool) {
	var out uint64
	var found bool
	protoFields(msg, func(n uint64, scalar uint64, _ []byte) bool {
		if n == num && !found {
			out, found = scalar, true
		}
		return true
	})
	return out, found
}

func (qs *quotaStore) postDevinProto(ctx context.Context, endpoint, key string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(devinRequest(key)))
	if err != nil {
		return nil, fmt.Errorf("build devin request: %w", err)
	}
	req.Header.Set("Content-Type", devinQuotaMediaType)
	req.Header.Set("Connect-Protocol-Version", connectProtocolV1)
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := qs.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("devin quota call: %w", err)
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	closeErr := resp.Body.Close()
	if readErr != nil {
		return nil, fmt.Errorf("read devin quota: %w", readErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("close devin quota: %w", closeErr)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("devin quota: %s", resp.Status)
	}
	return raw, nil
}

// fetchDevin reads the daily and weekly quota windows off GetUserStatus's
// plan status, as the CLI's own usage display does.
func (qs *quotaStore) fetchDevin(ctx context.Context, acct resolvedAccount, out *AccountQuota) error {
	raw, err := qs.postDevinProto(ctx, qs.endpoints.Devin, acct.value)
	if err != nil {
		return err
	}
	return parseDevinUserStatus(raw, out)
}

// parseDevinUserStatus fills out from a GetUserStatusResponse. Field numbers,
// read off the wire: 1 user_status; inside it 13 plan_status; inside that
// 1 plan_info (2 plan name), 14 daily remaining percent, 15 weekly, 17 daily
// reset unix, 18 weekly reset unix.
func parseDevinUserStatus(raw []byte, out *AccountQuota) error {
	userStatus := protoNested(raw, 1)
	if userStatus == nil {
		return fmt.Errorf("parse devin quota: no user status in %d bytes", len(raw))
	}
	planStatus := protoNested(userStatus, 13)
	if planStatus == nil {
		return errors.New("parse devin quota: no plan status")
	}
	if plan := protoNested(planStatus, 1); plan != nil {
		out.Plan = protoStringAt(plan, 2)
	}
	addWindow := func(name, label string, mins int, pctField, resetField uint64) {
		remaining, ok := protoScalarAt(planStatus, pctField)
		if !ok {
			return
		}
		win := QuotaWindow{
			Name:          name,
			Label:         label,
			UsedPercent:   normalizePercent(100 - float64(remaining)),
			WindowMinutes: mins,
		}
		if reset, ok := protoScalarAt(planStatus, resetField); ok && reset <= math.MaxInt64 {
			win.ResetsAt = time.Unix(int64(reset), 0).UTC()
		}
		out.Windows = append(out.Windows, win)
	}
	addWindow("1d", "daily", 1440, 14, 17)
	addWindow("7d", labelWindow7d, 10080, 15, 18)
	if len(out.Windows) == 0 {
		return errors.New("parse devin quota: no quota windows")
	}
	return nil
}

// fetchDevinModels lists what the CLI offers, server-filtered for the
// account. GetCliModelConfigs answers one entry per effort variant — some
// three hundred — but the CLI's own picker groups them under family names
// and configures families (preferred_family_models), so the list collapses
// to families: entry field 30 message field 1 is the family display name
// and entry field 23 message field 23 the family's base alias.
func (qs *quotaStore) fetchDevinModels(ctx context.Context, acct resolvedAccount) ([]Model, error) {
	raw, err := qs.postDevinProto(ctx, qs.endpoints.DevinModels, acct.value)
	if err != nil {
		return nil, err
	}
	return parseDevinCliModels(raw)
}

func parseDevinCliModels(raw []byte) ([]Model, error) {
	var models []Model
	seen := map[string]bool{}
	protoFields(raw, func(num uint64, _ uint64, entry []byte) bool {
		if num != 1 || entry == nil {
			return true
		}
		family := protoStringAt(protoNested(entry, 30), 1)
		base := protoStringAt(protoNested(entry, 23), 23)
		if base == "" {
			base = protoStringAt(entry, 22) // no family base: the variant itself
		}
		if family == "" {
			family = protoStringAt(entry, 1)
		}
		if base == "" || seen[base] {
			return true
		}
		seen[base] = true
		models = append(models, Model{ID: base, Name: family})
		return true
	})
	if len(models) == 0 {
		return nil, fmt.Errorf("parse devin models: no entries in %d bytes", len(raw))
	}
	return models, nil
}
