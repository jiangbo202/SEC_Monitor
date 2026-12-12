package discovery

import (
	"context"
	"crypto/sha256"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type secArchiveReview struct {
	valid   map[string]struct{}
	invalid map[string]string
}

func newSECArchiveReview(db *gorm.DB) *secArchiveReview {
	if db == nil {
		return nil
	}
	return &secArchiveReview{valid: map[string]struct{}{}, invalid: map[string]string{}}
}

func (r *secArchiveReview) accept(cik string) {
	if r != nil {
		r.valid[cik] = struct{}{}
	}
}

func (r *secArchiveReview) rejected(cik string) bool {
	if r == nil {
		return false
	}
	_, rejected := r.invalid[cik]
	return rejected
}

func (r *secArchiveReview) reject(ctx context.Context, cik string, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if r == nil {
		return err
	}
	delete(r.valid, cik)
	r.invalid[cik] = err.Error()
	return nil
}

func (r *secArchiveReview) persist(ctx context.Context, db *gorm.DB, domain, version string) error {
	if r == nil {
		return nil
	}
	now := time.Now().UTC()
	if err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := checkDiscoverySyncLease(ctx, tx); err != nil {
			return err
		}
		for cik, detail := range r.invalid {
			digest := sha256.Sum256([]byte(domain + "\x00" + cik))
			incident := DataQualityIncident{
				Fingerprint: fmt.Sprintf("%x", digest), Layer: DataLayerFact, Domain: domain, EntityKey: cik,
				Reason: "invalid_issuer_document", Source: "sec", SourceVersion: version, Status: DataQualityIncidentOpen,
				Retryable: true, OccurrenceCount: 1, Detail: detail, FirstObservedAt: now, LastObservedAt: now,
			}
			if err := tx.Clauses(clause.OnConflict{
				Columns: []clause.Column{{Name: "fingerprint"}},
				DoUpdates: clause.Assignments(map[string]any{
					"status": DataQualityIncidentOpen, "retryable": true, "source_version": version,
					"detail": detail, "resolved_at": nil, "last_observed_at": now, "updated_at": now,
					"occurrence_count": gorm.Expr("occurrence_count + 1"),
				}),
			}).Create(&incident).Error; err != nil {
				return err
			}
		}
		var open []DataQualityIncident
		if err := tx.Select("id", "entity_key").Where("domain = ? AND status = ?", domain, DataQualityIncidentOpen).Find(&open).Error; err != nil {
			return err
		}
		for _, incident := range open {
			if _, ok := r.valid[incident.EntityKey]; !ok {
				continue
			}
			if err := tx.Model(&DataQualityIncident{}).Where("id = ?", incident.ID).Updates(map[string]any{
				"status": DataQualityIncidentResolved, "retryable": false, "resolved_at": now, "updated_at": now,
			}).Error; err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("record SEC archive data quality: %w", err)
	}
	// Require at least 99% of the issuer documents we attempted to decode to
	// pass validation. A systemic schema change must stop publication.
	total := len(r.valid) + len(r.invalid)
	if len(r.invalid)*100 > total {
		return fmt.Errorf("SEC %s issuer validation failed for %d of %d documents (maximum 1%%)", domain, len(r.invalid), total)
	}
	return nil
}
