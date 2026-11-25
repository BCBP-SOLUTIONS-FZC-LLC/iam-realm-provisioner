package domain

// PlatformOperatorRoleName is the Keycloak realm-role that grants operator
// access to Commercial platform routes (CD-52). AuthZ Enrichment reads it
// from the access token and injects x-tenant-roles: platform_operator.
// Lives in domain (not the keycloak adapter) so inbound middleware and other
// non-adapter consumers can import it without a transitive gocloak dependency.
const PlatformOperatorRoleName = "platform_operator"

// PCIOwnerReviewerRoleName is the Keycloak realm-role that permits a platform
// operator to review provider certifications (B-O17, A-10). AuthZ Enrichment
// forwards it in x-tenant-roles; Billing gates POST
// /api/v1/operator/billing/provider-certifications/:id/review on its presence.
// Granted only to members named by the PCI owner group (BL-OQ-26).
const PCIOwnerReviewerRoleName = "pci_owner_reviewer"
