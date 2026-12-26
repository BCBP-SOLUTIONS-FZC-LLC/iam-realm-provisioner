package http

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/service"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/problem"
)

// ── RP-18 ─────────────────────────────────────────────────────────────────

type createGroupRequest struct {
	Name        string `json:"name" binding:"required,max=64"`
	DisplayName string `json:"display_name" binding:"max=256"`
}

// CreateGroup handles RP-18 (POST /api/v1/internal/tenants/:id/groups).
//
// @Summary      RP-18 — Create managed Keycloak group
// @Description  Creates a top-level Keycloak group for a dedicated-realm tenant. Enforces the naming rule ^[a-z][a-z0-9_]{2,63}$ (Validation 1). Returns 409 when a group with the same name already exists. Only available for tenants with a dedicated realm (not shared/trial).
// @Tags         Groups
// @Accept       json
// @Produce      json
// @Param        id       path      string              true  "Tenant UUID"  format(uuid)
// @Param        request  body      createGroupRequest  true  "Group create payload"
// @Success      201      {object}  service.GroupResult
// @Failure      400      {object}  ProblemResponse  "INVALID_REQUEST OR INVALID_GROUP_NAME"
// @Failure      404      {object}  ProblemResponse  "TENANT_REALM_NOT_FOUND"
// @Failure      409      {object}  ProblemResponse  "GROUP_ALREADY_EXISTS OR GROUP_REQUIRES_DEDICATED_REALM OR TENANT_OFFBOARDED"
// @Failure      500      {object}  ProblemResponse
// @Security     SystemRole
// @Security     TenantID
// @Router       /tenants/{id}/groups [post]
func (h *InternalHandler) CreateGroup(c *gin.Context) {
	if h.Group == nil {
		h.fallback.CreateGroup(c)
		return
	}
	tenantID, perr := parseTenantID(c)
	if perr != nil {
		gincommon.AbortWithProblem(c, perr)
		return
	}
	var req createGroupRequest
	if err := gincommon.ShouldBindJSON(c, &req); err != nil {
		gincommon.AbortWithProblem(c, err)
		return
	}
	result, err := h.Group.CreateGroup(c.Request.Context(), tenantID, service.CreateGroupRequest{
		Name:        req.Name,
		DisplayName: req.DisplayName,
	})
	if err != nil {
		gincommon.AbortWithProblem(c, domainErrToProblem(err))
		return
	}
	c.JSON(http.StatusCreated, result)
}

// ── RP-19 ─────────────────────────────────────────────────────────────────

// ListGroups handles RP-19 (GET /api/v1/internal/tenants/:id/groups).
//
// @Summary      RP-19 — List managed Keycloak groups
// @Description  Returns all ACTIVE groups for the tenant's dedicated Keycloak realm, with cached member counts.
// @Tags         Groups
// @Produce      json
// @Param        id  path  string  true  "Tenant UUID"  format(uuid)
// @Success      200  {object}  service.ListGroupsResult
// @Failure      400  {object}  ProblemResponse  "INVALID_REQUEST"
// @Failure      404  {object}  ProblemResponse  "TENANT_REALM_NOT_FOUND"
// @Failure      409  {object}  ProblemResponse  "GROUP_REQUIRES_DEDICATED_REALM"
// @Failure      500  {object}  ProblemResponse
// @Security     SystemRole
// @Security     TenantID
// @Router       /tenants/{id}/groups [get]
func (h *InternalHandler) ListGroups(c *gin.Context) {
	if h.Group == nil {
		h.fallback.ListGroups(c)
		return
	}
	tenantID, perr := parseTenantID(c)
	if perr != nil {
		gincommon.AbortWithProblem(c, perr)
		return
	}
	result, err := h.Group.ListGroups(c.Request.Context(), tenantID)
	if err != nil {
		gincommon.AbortWithProblem(c, domainErrToProblem(err))
		return
	}
	c.JSON(http.StatusOK, result)
}

// ── RP-20 ─────────────────────────────────────────────────────────────────

// DeleteGroup handles RP-20 (DELETE /api/v1/internal/tenants/:id/groups/:group_name).
//
// @Summary      RP-20 — Delete managed Keycloak group (with deletion protection)
// @Description  Deletes a Keycloak group if no active role mappings reference it. Implements the deletion-protection protocol: marks DELETING, checks GM-REF-1, restores ACTIVE on conflict or proceeds to delete and mark DELETED. Returns 409 GROUP_IN_USE when mappings exist. Returns 503 when the Group Mapping service is unavailable (fail closed).
// @Tags         Groups
// @Produce      json
// @Param        id          path  string  true  "Tenant UUID"  format(uuid)
// @Param        group_name  path  string  true  "Group name"
// @Success      204  "No Content"
// @Failure      404  {object}  ProblemResponse  "TENANT_REALM_NOT_FOUND OR GROUP_NOT_FOUND"
// @Failure      409  {object}  ProblemResponse  "GROUP_IN_USE OR GROUP_DELETING OR GROUP_REQUIRES_DEDICATED_REALM"
// @Failure      503  {object}  ProblemResponse  "GROUP_MAPPING_UNAVAILABLE"
// @Failure      500  {object}  ProblemResponse
// @Security     SystemRole
// @Security     TenantID
// @Router       /tenants/{id}/groups/{group_name} [delete]
func (h *InternalHandler) DeleteGroup(c *gin.Context) {
	if h.Group == nil {
		h.fallback.DeleteGroup(c)
		return
	}
	tenantID, perr := parseTenantID(c)
	if perr != nil {
		gincommon.AbortWithProblem(c, perr)
		return
	}
	groupName := c.Param("group_name")
	if err := h.Group.DeleteGroup(c.Request.Context(), tenantID, groupName); err != nil {
		gincommon.AbortWithProblem(c, domainErrToProblem(err))
		return
	}
	c.Status(http.StatusNoContent)
}

// ── RP-21 ─────────────────────────────────────────────────────────────────

type addGroupMemberRequest struct {
	UserID string `json:"user_id" binding:"required"`
}

// AddGroupMember handles RP-21 (POST /api/v1/internal/tenants/:id/groups/:group_name/members).
//
// @Summary      RP-21 — Add user to group
// @Description  Adds a Keycloak user (by UUID) to the named group in the tenant's realm.
// @Tags         Groups
// @Accept       json
// @Produce      json
// @Param        id          path      string                 true  "Tenant UUID"   format(uuid)
// @Param        group_name  path      string                 true  "Group name"
// @Param        request     body      addGroupMemberRequest  true  "User to add"
// @Success      201  "Created"
// @Failure      400  {object}  ProblemResponse  "INVALID_REQUEST"
// @Failure      404  {object}  ProblemResponse  "TENANT_REALM_NOT_FOUND OR GROUP_NOT_FOUND OR KEYCLOAK_USER_NOT_FOUND"
// @Failure      409  {object}  ProblemResponse  "USER_ALREADY_IN_GROUP"
// @Failure      500  {object}  ProblemResponse
// @Security     SystemRole
// @Security     TenantID
// @Router       /tenants/{id}/groups/{group_name}/members [post]
func (h *InternalHandler) AddGroupMember(c *gin.Context) {
	if h.Group == nil {
		h.fallback.AddGroupMember(c)
		return
	}
	tenantID, perr := parseTenantID(c)
	if perr != nil {
		gincommon.AbortWithProblem(c, perr)
		return
	}
	groupName := c.Param("group_name")
	var req addGroupMemberRequest
	if err := gincommon.ShouldBindJSON(c, &req); err != nil {
		gincommon.AbortWithProblem(c, err)
		return
	}
	userID, err := uuid.Parse(req.UserID)
	if err != nil {
		gincommon.AbortWithProblem(c, problem.NewError(realmInvalidRequest, "user_id must be a valid UUID"))
		return
	}
	if addErr := h.Group.AddGroupMember(c.Request.Context(), tenantID, groupName, userID); addErr != nil {
		gincommon.AbortWithProblem(c, domainErrToProblem(addErr))
		return
	}
	c.Status(http.StatusCreated)
}

// ── RP-22 ─────────────────────────────────────────────────────────────────

// RemoveGroupMember handles RP-22 (DELETE /api/v1/internal/tenants/:id/groups/:group_name/members/:user_id).
//
// @Summary      RP-22 — Remove user from group
// @Description  Removes a Keycloak user from the named group. Idempotent: removing an absent member succeeds.
// @Tags         Groups
// @Produce      json
// @Param        id          path  string  true  "Tenant UUID"   format(uuid)
// @Param        group_name  path  string  true  "Group name"
// @Param        user_id     path  string  true  "Keycloak user UUID"  format(uuid)
// @Success      204  "No Content"
// @Failure      404  {object}  ProblemResponse  "TENANT_REALM_NOT_FOUND OR GROUP_NOT_FOUND"
// @Failure      500  {object}  ProblemResponse
// @Security     SystemRole
// @Security     TenantID
// @Router       /tenants/{id}/groups/{group_name}/members/{user_id} [delete]
func (h *InternalHandler) RemoveGroupMember(c *gin.Context) {
	if h.Group == nil {
		h.fallback.RemoveGroupMember(c)
		return
	}
	tenantID, perr := parseTenantID(c)
	if perr != nil {
		gincommon.AbortWithProblem(c, perr)
		return
	}
	groupName := c.Param("group_name")
	userID, err := uuid.Parse(c.Param("user_id"))
	if err != nil {
		gincommon.AbortWithProblem(c, problem.NewError(realmInvalidRequest, "user_id path param must be a valid UUID"))
		return
	}
	if removeErr := h.Group.RemoveGroupMember(c.Request.Context(), tenantID, groupName, userID); removeErr != nil {
		gincommon.AbortWithProblem(c, domainErrToProblem(removeErr))
		return
	}
	c.Status(http.StatusNoContent)
}

// ── RP-23 ─────────────────────────────────────────────────────────────────

// GetGroupState handles RP-23 (GET /api/v1/internal/tenants/:id/groups/:group_name/state).
//
// @Summary      RP-23 — Internal group existence check (called by GM-5)
// @Description  Returns the lifecycle state of a named group for a tenant. Called by GM-5 before creating a role mapping (Validation 2). Returns ACTIVE, DELETING, or DELETED. GM-5 must reject mapping writes for any state other than ACTIVE. Returns 404 GROUP_NOT_FOUND for non-existent and DELETED groups.
// @Tags         Groups
// @Produce      json
// @Param        id          path  string  true  "Tenant UUID"  format(uuid)
// @Param        group_name  path  string  true  "Group name"
// @Success      200  {object}  service.GroupStateResult
// @Failure      404  {object}  ProblemResponse  "TENANT_REALM_NOT_FOUND OR GROUP_NOT_FOUND"
// @Failure      409  {object}  ProblemResponse  "GROUP_DELETING"
// @Failure      500  {object}  ProblemResponse
// @Security     SystemRole
// @Router       /tenants/{id}/groups/{group_name}/state [get]
func (h *InternalHandler) GetGroupState(c *gin.Context) {
	if h.Group == nil {
		h.fallback.GetGroupState(c)
		return
	}
	tenantID, perr := parseTenantID(c)
	if perr != nil {
		gincommon.AbortWithProblem(c, perr)
		return
	}
	groupName := c.Param("group_name")
	result, err := h.Group.GetGroupState(c.Request.Context(), tenantID, groupName)
	if err != nil {
		gincommon.AbortWithProblem(c, domainErrToProblem(err))
		return
	}
	// Translate DELETING state to 409 GROUP_DELETING so GM-5 rejects mapping
	// writes correctly without having to interpret the state string itself.
	if result.State == "DELETING" {
		gincommon.AbortWithProblem(c, problem.NewError(realmGroupDeleting,
			"group deletion is in progress; mapping writes are not allowed"))
		return
	}
	c.JSON(http.StatusOK, result)
}
