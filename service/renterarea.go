package service

import (
	"fmt"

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

// InvoicePDF is the document of the invoice as it was issued.
func (s *Service) InvoicePDF(id int) ([]byte, error) {
	return s.store.InvoicePDF(id)
}
