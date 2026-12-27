package contact

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/warmbly/warmbly/internal/config"
	"github.com/warmbly/warmbly/internal/email"
	"github.com/warmbly/warmbly/internal/errx"
	"github.com/warmbly/warmbly/internal/models"
	"github.com/warmbly/warmbly/internal/pkg/mailhost"
	"github.com/warmbly/warmbly/internal/utils"
	"github.com/warmbly/warmbly/internal/utils/paging"
	"github.com/warmbly/warmbly/internal/utils/validate"
)

// checkContactLimit refuses a batch of new contacts that would take the
// organization past its ceiling. Callers that write in chunks (the importer)
// must ask once for the whole batch, or a rejected chunk turns one plan
// problem into one error per row.
func (s *contactService) checkContactLimit(ctx context.Context, orgID uuid.UUID, adding int) *errx.Error {
	if s.limits == nil || adding <= 0 {
		return nil
	}
	limit, xerr := s.limits.ContactLimit(ctx, orgID)
	if xerr != nil || limit <= 0 {
		return xerr
	}
	have, xerr := s.contactRepository.GetContactCount(ctx, orgID)
	if xerr != nil {
		return xerr
	}
	if have+adding > limit {
		return errx.ContactLimitReached(have, limit, adding)
	}
	return nil
}

// newAddresses counts the distinct addresses in contacts the organization does not hold yet.
func (s *contactService) newAddresses(ctx context.Context, userID string, orgID uuid.UUID, contacts []models.AddContact) (int, *errx.Error) {
	uid, err := uuid.Parse(userID)
	if err != nil {
		return 0, errx.ErrUuid
	}
	seen := make(map[string]bool, len(contacts))
	emails := make([]string, 0, len(contacts))
	for i := range contacts {
		e, ok := email.Normalize(contacts[i].Email)
		if ok && !seen[e] {
			seen[e] = true
			emails = append(emails, e)
		}
	}
	existing, _, xerr := s.contactRepository.ImportLookup(ctx, orgID, uid, emails)
	if xerr != nil {
		return 0, xerr
	}
	return len(emails) - len(existing), nil
}

func (s *contactService) Add(ctx context.Context, userID string, orgID uuid.UUID, contacts []models.AddContact) ([]models.Contact, *errx.Error) {
	if xerr := s.checkContactLimit(ctx, orgID, len(contacts)); xerr != nil {
		if xerr.Identifier != errx.ContactLimitReachedCode {
			return nil, xerr
		}
		// Re-adding an address the workspace holds updates it, so only new ones count.
		fresh, lerr := s.newAddresses(ctx, userID, orgID, contacts)
		if lerr != nil {
			return nil, lerr
		}
		if xerr := s.checkContactLimit(ctx, orgID, fresh); xerr != nil {
			return nil, xerr
		}
	}

	// Checked before the write so an unknown segment is a 400 rather than a
	// silently-skipped link. The override itself is written inside the
	// repository's transaction, so a contact is never created without the
	// segment membership the caller asked for.
	if xerr := s.checkSegmentTargets(ctx, orgID, contacts); xerr != nil {
		return nil, xerr
	}

	created, xerr := s.contactRepository.Add(ctx, userID, orgID, contacts)
	if xerr != nil {
		return nil, xerr
	}

	s.publishContactsReload(ctx, userID, "contacts:add", orgID)
	var attached []string
	for i := range contacts {
		attached = append(attached, contacts[i].Campaigns...)
	}
	s.wakeCampaigns(ctx, orgID, attached)
	s.syncSegmentCampaigns(ctx, orgID)
	s.emitCreated(ctx, orgID, contacts, created)
	return created, nil
}

// checkSegmentTargets rejects a create whose segments do not exist in the
// organization. Existence is checked once for the whole batch, so N contacts
// naming the same segment cost one lookup; the repository writes the overrides
// itself, inside the same transaction as the contacts.
func (s *contactService) checkSegmentTargets(ctx context.Context, orgID uuid.UUID, contacts []models.AddContact) *errx.Error {
	var raw []string
	for i := range contacts {
		raw = append(raw, contacts[i].Segments...)
	}
	if len(raw) == 0 {
		return nil
	}
	_, xerr := s.parseSegmentIDs(ctx, orgID, raw)
	return xerr
}

func (s *contactService) Search(ctx context.Context, orgID, cursor, category, limit string, filters models.SearchContacts) (*models.ContactsResult, *errx.Error) {
	cursorPos, err := paging.DecodeSortCursor(cursor)
	if err != nil {
		return nil, err
	}
	categoryId, err := validate.Uuid(category)
	if err != nil {
		return nil, err
	}

	limitN, err := validate.Limit(limit, config.PageLimitMax)
	if err != nil {
		return nil, err
	}

	if err := validateLeadFilters(filters); err != nil {
		return nil, err
	}
	if err := validateSort(filters); err != nil {
		return nil, err
	}
	if err := validateMailHosts(filters); err != nil {
		return nil, err
	}

	return s.contactRepository.Search(ctx, orgID, categoryId, cursorPos, filters, limitN)
}

func (s *contactService) SearchResearch(ctx context.Context, orgID uuid.UUID, cursor, limit string, req models.ContactResearchSearchRequest) (*models.ContactResearchSearchResult, *errx.Error) {
	invalidPage := func(message string) *errx.Error {
		return errx.NewWithIdentifier(errx.BadRequest, "invalid_research_search_pagination", message)
	}
	pageSize := 100
	if limit != "" {
		n, err := strconv.ParseUint(limit, 10, 16)
		if err != nil || n < 1 || n > 500 {
			return nil, invalidPage("limit must be an integer from 1 to 500")
		}
		pageSize = int(n)
	}
	if xerr := normalizeResearchSearch(&req); xerr != nil {
		return nil, xerr
	}
	encoded, err := json.Marshal(req)
	if err != nil {
		return nil, errx.InternalError()
	}
	key := fmt.Sprintf("research-v1:%x", sha256.Sum256(append([]byte(orgID.String()), encoded...)))
	q := models.ContactResearchSearchQuery{ContactResearchSearchRequest: req, Limit: pageSize}
	if cursor != "" {
		if len(cursor) > 512 {
			return nil, invalidPage("invalid cursor")
		}
		pos, xerr := paging.DecodeSortCursor(cursor)
		if xerr != nil || pos == nil || pos.Sort != key || pos.ID == uuid.Nil {
			return nil, invalidPage("invalid cursor or changed filters")
		}
		q.After = &models.ContactResearchSearchPosition{ID: pos.ID}
		if pos.Value != nil {
			t, err := time.Parse(time.RFC3339Nano, *pos.Value)
			if err != nil {
				return nil, invalidPage("invalid cursor timestamp")
			}
			q.After.LastCheckedAt = &t
		}
	}
	rows, xerr := s.contactRepository.SearchResearch(ctx, orgID, q)
	if xerr != nil {
		return nil, xerr
	}
	if rows == nil {
		rows = []models.ContactResearchSearchRow{}
	}
	result := &models.ContactResearchSearchResult{Data: rows}
	if len(rows) > pageSize {
		result.Data = rows[:pageSize]
		last := rows[pageSize-1]
		var value *string
		if t := last.Research.LastCheckedAt; t != nil {
			stamp := t.UTC().Format(time.RFC3339Nano)
			value = &stamp
		}
		result.Pagination.HasMore = true
		result.Pagination.NextCursor = paging.EncodeSort(key, value, last.ID)
	}
	return result, nil
}

func normalizeResearchSearch(req *models.ContactResearchSearchRequest) *errx.Error {
	if req.Research.IncludeNeverChecked != nil && req.Research.CheckedBefore == nil {
		return errx.NewWithIdentifier(errx.BadRequest, "invalid_research_search_filter", "include_never_checked requires checked_before")
	}
	f := &req.Filters
	for _, ids := range []*[]string{&f.CampaignIDs, &f.CategoryIDs, &f.SegmentIDs} {
		if len(*ids) == 0 {
			*ids = nil
			continue
		}
		normalized := make([]string, len(*ids))
		for i, raw := range *ids {
			id, err := uuid.Parse(raw)
			if err != nil || id == uuid.Nil {
				return errx.NewWithIdentifier(errx.BadRequest, "invalid_research_search_filter", "contact filter IDs must be UUIDs")
			}
			normalized[i] = id.String()
		}
		*ids = normalized
	}
	if len(f.CustomFieldFilters) == 0 {
		f.CustomFieldFilters = nil
	}
	if len(f.MailHosts) == 0 {
		f.MailHosts = nil
	}
	for _, field := range []**time.Time{&f.CreatedAfter, &f.CreatedBefore, &f.UpdatedAfter, &f.UpdatedBefore, &req.Research.CheckedBefore, &req.Research.NoFailureSince} {
		if *field == nil {
			continue
		}
		t := (*field).UTC()
		if field == &req.Research.CheckedBefore || field == &req.Research.NoFailureSince {
			// Both comparisons need a ceiling because stored timestamps lie on microsecond boundaries.
			if floor := t.Truncate(time.Microsecond); floor.Before(t) {
				t = floor.Add(time.Microsecond)
			}
		}
		if t.Year() < 0 || t.Year() > 9999 {
			return errx.NewWithIdentifier(errx.BadRequest, "invalid_research_search_filter", "filter timestamps must remain within years 0000 through 9999 after UTC normalization")
		}
		*field = &t
	}
	if xerr := validateLeadFilters(*f); xerr != nil {
		return xerr
	}
	return validateMailHosts(*f)
}

// validateSort rejects a custom-field sort whose key could never name a field.
// A bare column name that is unknown still falls back to created_at, which is
// the published behaviour; the custom form is new and can be strict.
func validateSort(filters models.SearchContacts) *errx.Error {
	key, ok := models.ContactSortCustomField(filters.SortBy)
	if !ok {
		return nil
	}
	if !utils.IsValidJSONKey(key) {
		return errx.NewWithIdentifier(errx.BadRequest, "invalid_sort_by", "invalid sort_by: custom field name must "+utils.JSONKeyRules)
	}
	return nil
}

// validateMailHosts refuses a provider filter naming no known host; "" is
// allowed and matches contacts the provider sweep has not reached yet.
func validateMailHosts(filters models.SearchContacts) *errx.Error {
	for _, h := range filters.MailHosts {
		if !mailhost.Valid(h) {
			return errx.NewWithIdentifier(errx.BadRequest, "invalid_mail_host", "invalid mail_hosts: unknown provider "+strconv.Quote(h))
		}
	}
	return nil
}

// validateLeadFilters gates the single-campaign Leads-view filters: an unknown
// value or the wrong campaign cardinality is a client contract error (400 with
// a stable code), not a silently-ignored no-op.
func validateLeadFilters(filters models.SearchContacts) *errx.Error {
	if filters.LeadStatus != "" && !models.ValidLeadStatus(filters.LeadStatus) {
		return errx.NewWithIdentifier(errx.BadRequest, "invalid_lead_status", "invalid lead_status")
	}
	if filters.Engagement != "" && !models.ValidLeadEngagement(filters.Engagement) {
		return errx.NewWithIdentifier(errx.BadRequest, "invalid_engagement", "invalid engagement")
	}
	if (filters.LeadStatus != "" || filters.Engagement != "") && len(filters.CampaignIDs) != 1 {
		return errx.NewWithIdentifier(errx.BadRequest, "lead_filter_requires_campaign", "lead_status and engagement require exactly one campaign_id")
	}
	return nil
}

func (s *contactService) SearchCounts(ctx context.Context, orgID string) (*models.ContactsCounts, *errx.Error) {
	return s.contactRepository.SearchCounts(ctx, orgID)
}

func (s *contactService) ListCustomFieldKeys(ctx context.Context, orgID uuid.UUID) ([]string, *errx.Error) {
	keys, err := s.contactRepository.DistinctCustomFieldKeys(ctx, orgID)
	if err != nil {
		return nil, errx.InternalError()
	}
	return keys, nil
}

func (s *contactService) CampaignLeadCounts(ctx context.Context, orgID, campaignID string) (*models.CampaignLeadCounts, *errx.Error) {
	if _, err := validate.Uuid(campaignID); err != nil {
		return nil, err
	}
	return s.contactRepository.CampaignLeadCounts(ctx, orgID, campaignID)
}

func (s *contactService) BulkUpdate(ctx context.Context, userID string, orgID uuid.UUID, data *models.BulkEditContactsData) ([]models.Contact, *errx.Error) {
	updated, xerr := s.contactRepository.BulkUpdate(ctx, userID, orgID, data)
	if xerr != nil {
		return nil, xerr
	}

	s.publishContactsReload(ctx, userID, "contacts:bulk_update", orgID)
	s.wakeCampaigns(ctx, orgID, data.AddCampaigns)
	s.syncSegmentCampaigns(ctx, orgID)
	return updated, nil
}

func (s *contactService) Update(ctx context.Context, userID, contactID string, orgID uuid.UUID, data *models.UpdateContact) (*models.Contact, *errx.Error) {
	updated, xerr := s.contactRepository.Update(ctx, userID, contactID, orgID, data)
	if xerr != nil {
		return nil, xerr
	}

	s.publishContactsReload(ctx, userID, "contacts:update:"+contactID, orgID)
	s.wakeCampaigns(ctx, orgID, data.Campaigns)
	s.syncSegmentCampaigns(ctx, orgID)
	return updated, nil
}

func (s *contactService) BulkDelete(ctx context.Context, userID string, orgID uuid.UUID, contactIDs []string) *errx.Error {
	if xerr := s.contactRepository.BulkDelete(ctx, userID, orgID, contactIDs); xerr != nil {
		return xerr
	}

	s.publishContactsReload(ctx, userID, "contacts:bulk_delete", orgID)
	return nil
}

func (s *contactService) Delete(ctx context.Context, userID string, orgID uuid.UUID, contactID string) *errx.Error {
	if xerr := s.contactRepository.Delete(ctx, userID, orgID, contactID); xerr != nil {
		return xerr
	}

	s.publishContactsReload(ctx, userID, "contacts:delete:"+contactID, orgID)
	return nil
}

func (s *contactService) GetDetail(ctx context.Context, userID uuid.UUID, orgID *uuid.UUID, contactID uuid.UUID) (*models.ContactDetail, *errx.Error) {
	detail, xerr := s.contactRepository.GetDetail(ctx, userID, orgID, contactID)
	if xerr != nil || detail == nil {
		return detail, xerr
	}
	if s.explainer != nil {
		detail.Verification = s.explainer.Explain(ctx, contactID)
	}
	return detail, nil
}

func (s *contactService) GetByEmail(ctx context.Context, orgID *uuid.UUID, email string) (*models.Contact, *errx.Error) {
	if orgID == nil || strings.TrimSpace(email) == "" {
		return nil, nil
	}
	// The repo already returns (nil, nil) when no contact matches, so an
	// unknown sender flows through as a clean "no contact" rather than an error.
	return s.contactRepository.GetByEmailAndOrganization(ctx, *orgID, email)
}

func (s *contactService) LookupSender(ctx context.Context, orgID *uuid.UUID, email string, thread models.ContactLookupThread) (*models.ContactLookup, *errx.Error) {
	out := &models.ContactLookup{}
	if orgID == nil {
		return out, nil
	}
	if strings.TrimSpace(email) != "" {
		contact, xerr := s.contactRepository.GetByEmailAndOrganization(ctx, *orgID, email)
		if xerr != nil {
			return nil, xerr
		}
		if contact != nil {
			out.Contact, out.Match = contact, models.ContactLookupMatchEmail
			return out, nil
		}
	}
	contact, xerr := s.contactRepository.GetByThreadAndOrganization(ctx, *orgID, thread)
	if xerr != nil {
		return nil, xerr
	}
	if contact != nil {
		out.Contact, out.Match = contact, models.ContactLookupMatchThread
	}
	return out, nil
}

func (s *contactService) ListSentEmails(ctx context.Context, orgID, contactID uuid.UUID, limit int, beforeSentAt *time.Time, beforeTaskID *uuid.UUID) (*models.ContactSentEmailsResult, *errx.Error) {
	return s.contactRepository.ListSentEmails(ctx, orgID, contactID, limit, beforeSentAt, beforeTaskID)
}

func (s *contactService) ListTimeline(ctx context.Context, orgID, contactID uuid.UUID, limit int, cursor *models.ContactTimelineKey) (*models.ContactTimelineResult, *errx.Error) {
	return s.contactRepository.ListTimeline(ctx, orgID, contactID, limit, cursor)
}
