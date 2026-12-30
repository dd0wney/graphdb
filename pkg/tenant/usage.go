package tenant

import (
	"fmt"
	"time"

	"github.com/dd0wney/graphdb/pkg/tenantid"
)

// The usage counters of the Registry. They have their own lock, stay in memory
// and start from zero after a restart.

// GetUsage returns a copy of the usage of a tenant.
func (r *Registry) GetUsage(id string) (*TenantUsage, error) {
	if _, err := r.State().Get(id); err != nil {
		return nil, err
	}
	r.usageMu.RLock()
	defer r.usageMu.RUnlock()
	if usage, ok := r.usage[tenantid.TenantID(id)]; ok {
		c := *usage
		return &c, nil
	}
	return NewTenantUsage(id), nil
}

// UpdateUsage sets the usage of a tenant.
func (r *Registry) UpdateUsage(id string, nodeCount, edgeCount, storageBytes int64) error {
	if _, err := r.State().Get(id); err != nil {
		return err
	}
	r.changeUsage(id, func(u *TenantUsage) {
		u.NodeCount, u.EdgeCount, u.StorageBytes = nodeCount, edgeCount, storageBytes
	})
	return nil
}

// IncrementNodeCount adds one to the node count of a tenant.
func (r *Registry) IncrementNodeCount(id string) error {
	r.changeUsage(id, func(u *TenantUsage) { u.NodeCount++ })
	return nil
}

// DecrementNodeCount takes one from the node count, but not below zero.
func (r *Registry) DecrementNodeCount(id string) error {
	r.changeUsage(id, func(u *TenantUsage) { u.NodeCount = max(u.NodeCount-1, 0) })
	return nil
}

// IncrementEdgeCount adds one to the edge count of a tenant.
func (r *Registry) IncrementEdgeCount(id string) error {
	r.changeUsage(id, func(u *TenantUsage) { u.EdgeCount++ })
	return nil
}

// DecrementEdgeCount takes one from the edge count, but not below zero.
func (r *Registry) DecrementEdgeCount(id string) error {
	r.changeUsage(id, func(u *TenantUsage) { u.EdgeCount = max(u.EdgeCount-1, 0) })
	return nil
}

func (r *Registry) changeUsage(id string, change func(*TenantUsage)) {
	r.usageMu.Lock()
	defer r.usageMu.Unlock()
	usage, ok := r.usage[tenantid.TenantID(id)]
	if !ok {
		usage = NewTenantUsage(id)
		r.usage[tenantid.TenantID(id)] = usage
	}
	change(usage)
	usage.LastUpdated = time.Now().UnixMilli()
}

// CheckNodeQuota reports whether a tenant can create a new node.
func (r *Registry) CheckNodeQuota(id string) error {
	return r.checkQuota(id, (*TenantUsage).CheckNodeQuota)
}

// CheckEdgeQuota reports whether a tenant can create a new edge.
func (r *Registry) CheckEdgeQuota(id string) error {
	return r.checkQuota(id, (*TenantUsage).CheckEdgeQuota)
}

func (r *Registry) checkQuota(id string, check func(*TenantUsage, *TenantQuota) error) error {
	record, err := r.State().Get(id)
	if err != nil {
		return err
	}
	usage, err := r.GetUsage(id)
	if err != nil {
		return fmt.Errorf("check quota: %w", err)
	}
	return check(usage, record.Quota)
}

// GetTenantInfo returns a summary of a tenant with its usage.
func (r *Registry) GetTenantInfo(id string) (*TenantInfo, error) {
	record, err := r.State().Get(id)
	if err != nil {
		return nil, err
	}
	usage, err := r.GetUsage(id)
	if err != nil {
		return nil, err
	}
	info := &TenantInfo{
		ID:        record.ID,
		Name:      record.Name,
		Status:    record.Status,
		NodeCount: usage.NodeCount,
		EdgeCount: usage.EdgeCount,
	}
	if record.Quota != nil {
		info.QuotaUsage = NewQuotaUsage(record.Quota, usage)
	}
	return info, nil
}
