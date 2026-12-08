package service

import (
	"fmt"

	"github.com/google/uuid"
	"github.com/mike76-dev/sombrero/stores"
)

// Invoices lists the renter's issued invoices, newest first, the way the store orders them.
func (s *Service) Invoices(renter int) ([]stores.Invoice, error) {
	invoices, err := s.store.Invoices(renter)
	if err != nil {
		return nil, err
	}
	issued := invoices[:0]
	for _, inv := range invoices {
		if inv.Status != stores.InvoiceDraft {
			issued = append(issued, inv)
		}
	}
	return issued, nil
}

// InvoiceByNumber is the renter's invoice with the number; another renter's is
// stores.ErrNotFound, so that a number tells nobody anything.
func (s *Service) InvoiceByNumber(renter int, number string) (stores.Invoice, error) {
	inv, err := s.store.InvoiceByNumber(number)
	if err != nil {
		return stores.Invoice{}, err
	}
	if inv.Renter != renter {
		return stores.Invoice{}, fmt.Errorf("invoice of another renter: %w", stores.ErrNotFound)
	}
	return inv, nil
}

// Workgroups lists the renter's workgroups, oldest first.
func (s *Service) Workgroups(renter int) ([]stores.Workgroup, error) {
	return s.store.RenterWorkgroups(renter)
}

// WorkgroupOf is the renter's workgroup with the UUID; anybody else's is stores.ErrNotFound.
func (s *Service) WorkgroupOf(renter int, id string) (stores.Workgroup, error) {
	u, err := uuid.Parse(id)
	if err != nil {
		return stores.Workgroup{}, fmt.Errorf("not a workgroup: %w", stores.ErrNotFound)
	}
	wg, err := s.store.FindWorkgroup(u)
	if err != nil {
		return stores.Workgroup{}, err
	}
	if wg.ID == 0 || wg.Renter != renter {
		return stores.Workgroup{}, fmt.Errorf("workgroup of another renter: %w", stores.ErrNotFound)
	}
	return wg, nil
}

// InvoicePDF is the document of the invoice as it was issued.
func (s *Service) InvoicePDF(id int) ([]byte, error) {
	return s.store.InvoicePDF(id)
}
