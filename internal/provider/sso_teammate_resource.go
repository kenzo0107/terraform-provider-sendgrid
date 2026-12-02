// Copyright (c) HashiCorp, Inc.
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/boolvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	"github.com/kenzo0107/sendgrid"
	"github.com/kenzo0107/terraform-provider-sendgrid/flex"
)

// subuserAccessInvalidScopeReason explains a SendGrid behaviour that is easy to hit and hard to
// diagnose: sender_verification_legacy is assigned automatically to teammates at the parent
// account level, so it reads as an ordinary scope, but it is not valid inside subuser_access.
const subuserAccessInvalidScopeReason = "This scope is assigned automatically at the parent " +
	"account level and is not valid inside subuser_access. SendGrid discards the whole " +
	"subuser_access block without reporting an error when it is present, creating the teammate " +
	"with default scopes only"

// Ensure provider defined types fully satisfy framework interfaces.
var _ resource.Resource = &ssoTeammateResource{}
var _ resource.ResourceWithImportState = &ssoTeammateResource{}

func newSSOTeammateResource() resource.Resource {
	return &ssoTeammateResource{}
}

type ssoTeammateResource struct {
	client *sendgrid.Client
	// teammates is invalidated after every write because SSO teammates appear
	// in GET /v3/teammates, which sendgrid_teammate and data.sendgrid_teammate read.
	teammates *teammateCache
}

type ssoSubuserAccessResourceModel struct {
	ID             types.Int64    `tfsdk:"id"`
	PermissionType types.String   `tfsdk:"permission_type"`
	Scopes         []types.String `tfsdk:"scopes"`
}

func toInputSubuserAccess(model ssoSubuserAccessResourceModel) sendgrid.InputSubuserAccess {
	input := sendgrid.InputSubuserAccess{
		ID:             model.ID.ValueInt64(),
		PermissionType: model.PermissionType.ValueString(),
		Scopes:         []string{},
	}

	for _, scope := range model.Scopes {
		input.Scopes = append(input.Scopes, scope.ValueString())
	}

	return input
}

func toInputSubuserAccessArray(subuserAccess []ssoSubuserAccessResourceModel) []sendgrid.InputSubuserAccess {
	saArrayInput := make([]sendgrid.InputSubuserAccess, 0, len(subuserAccess))
	for _, sa := range subuserAccess {
		saArrayInput = append(saArrayInput, toInputSubuserAccess(sa))
	}
	return saArrayInput
}

func fromOutputSubuserAccess(output sendgrid.OutputSubuserAccess) ssoSubuserAccessResourceModel {
	model := ssoSubuserAccessResourceModel{
		ID:             types.Int64Value(output.ID),
		PermissionType: types.StringValue(output.PermissionType),
		Scopes:         nil,
	}

	if len(output.Scopes) > 0 {
		model.Scopes = make([]types.String, 0, len(output.Scopes))
		for _, scope := range output.Scopes {
			model.Scopes = append(model.Scopes, types.StringValue(scope))
		}
	}

	return model
}

func fromOutputSubuserAccessArray(output []sendgrid.OutputSubuserAccess) []ssoSubuserAccessResourceModel {
	if len(output) == 0 {
		return nil
	}

	saArrayOutput := make([]ssoSubuserAccessResourceModel, 0, len(output))
	for _, sa := range output {
		saArrayOutput = append(saArrayOutput, fromOutputSubuserAccess(sa))
	}
	return saArrayOutput
}

func fromSendgridSubuserAccess(output sendgrid.SubuserAccess) ssoSubuserAccessResourceModel {
	model := ssoSubuserAccessResourceModel{
		ID:             types.Int64Value(output.ID),
		PermissionType: types.StringValue(output.PermissionType),
		Scopes:         nil,
	}

	if len(output.Scopes) > 0 {
		model.Scopes = make([]types.String, 0, len(output.Scopes))
		for _, scope := range output.Scopes {
			model.Scopes = append(model.Scopes, types.StringValue(scope))
		}
	}

	return model
}

func fromSendgridSubuserAccessArray(output []sendgrid.SubuserAccess) []ssoSubuserAccessResourceModel {
	if len(output) == 0 {
		return nil
	}

	saArrayOutput := make([]ssoSubuserAccessResourceModel, 0, len(output))
	for _, sa := range output {
		saArrayOutput = append(saArrayOutput, fromSendgridSubuserAccess(sa))
	}
	return saArrayOutput
}

// filterUndeclaredSubuserAccessScopes drops the scopes SendGrid added on its own from the
// subuser access returned by the read API.
//
// SendGrid assigns a baseline of read scopes inside subuser_access (mail_settings.read,
// stats.read, user.* and others) in addition to the requested ones. The exact list is not
// documented and appears to depend on the account settings, so it cannot be filtered by a
// fixed list the way autoScopes is. Instead, scopes that the state does not declare for the
// same subuser are treated as unmanaged and dropped before storing, which keeps
// configurations that do not list the baseline free of a permanent diff. Removing a
// declared scope outside Terraform still surfaces as drift, because filtering cannot
// resurrect a scope the API stopped returning. Entries for subusers unknown to the state
// (e.g. right after import) are kept as returned.
func filterUndeclaredSubuserAccessScopes(state, fetched []ssoSubuserAccessResourceModel) []ssoSubuserAccessResourceModel {
	if len(fetched) == 0 || len(state) == 0 {
		return fetched
	}

	declared := make(map[int64]map[string]struct{}, len(state))
	for _, sa := range state {
		scopes := make(map[string]struct{}, len(sa.Scopes))
		for _, s := range sa.Scopes {
			scopes[s.ValueString()] = struct{}{}
		}
		declared[sa.ID.ValueInt64()] = scopes
	}

	filtered := make([]ssoSubuserAccessResourceModel, 0, len(fetched))
	for _, sa := range fetched {
		scopes, ok := declared[sa.ID.ValueInt64()]
		if !ok {
			filtered = append(filtered, sa)
			continue
		}
		var kept []types.String
		for _, s := range sa.Scopes {
			if _, ok := scopes[s.ValueString()]; ok {
				kept = append(kept, s)
			}
		}
		sa.Scopes = kept
		filtered = append(filtered, sa)
	}
	return filtered
}

type ssoTeammateResourceModel struct {
	ID            types.String                    `tfsdk:"id"`
	Email         types.String                    `tfsdk:"email"`
	IsAdmin       types.Bool                      `tfsdk:"is_admin"`
	Scopes        []types.String                  `tfsdk:"scopes"`
	Username      types.String                    `tfsdk:"username"`
	FirstName     types.String                    `tfsdk:"first_name"`
	LastName      types.String                    `tfsdk:"last_name"`
	SubuserAccess []ssoSubuserAccessResourceModel `tfsdk:"subuser_access"`
}

// isSubuserAccessForbidden reports whether err is the 403 that GET /v3/teammates/{name}/subuser_access
// returns to accounts that cannot use Subusers (for example, a Subuser account itself), or to API keys
// without subusers.* scopes.
// SendGrid returns {"message": "..."} for it, which the client turns into an error carrying the HTTP
// status code. Other 403 responses that come back as {"errors": [...]} are plain errors without a status
// code, so they are not matched and keep failing as before.
func isSubuserAccessForbidden(err error) bool {
	var sc interface{ HTTPStatusCode() int }
	return errors.As(err, &sc) && sc.HTTPStatusCode() == http.StatusForbidden
}

// getTeammateSubuserAccess reads the Subuser access of a teammate.
// When the resource does not manage subuser_access and the account cannot read it
// (see isSubuserAccessForbidden), it returns an empty result and skipped=true instead of an error,
// so that teammates can still be read and imported.
func (r *ssoTeammateResource) getTeammateSubuserAccess(ctx context.Context, email string, managesSubuserAccess bool) (sa *sendgrid.OutputGetTeammateSubuserAccess, skipped bool, err error) {
	sa, err = r.client.GetTeammateSubuserAccess(ctx, email, &sendgrid.InputGetTeammateSubuserAccess{Username: email})
	if err != nil {
		if !managesSubuserAccess && isSubuserAccessForbidden(err) {
			return &sendgrid.OutputGetTeammateSubuserAccess{}, true, nil
		}
		return nil, false, err
	}
	return sa, false, nil
}

// subuserAccessSkippedWarning is shown when getTeammateSubuserAccess skipped a 403.
func subuserAccessSkippedWarning(email string) (string, string) {
	return "SSO teammate subuser access was not read",
		fmt.Sprintf("SendGrid returned 403 Forbidden for the subuser access of %q, so it was treated as having no subuser access. "+
			"If this teammate has subuser access, the state does not reflect it. "+
			"This happens on accounts that cannot use Subusers, such as a Subuser account, and with API keys "+
			"without subusers.* scopes on accounts that use Subusers. In the latter case, add those scopes to "+
			"the API key so that subuser access is read.", email)
}

func (r *ssoTeammateResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_sso_teammate"
}

func (r *ssoTeammateResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: `
Provides a SSO Teammate resource.

SSO Teammates is an account administration and security tool designed to help manage multiple users on a single SendGrid account. Teammates is built for groups of shared users, where each user has a different role and thus requires access to different SendGrid features.

For more detailed information, please see the [SendGrid documentation](https://docs.sendgrid.com/glossary/teammates).
		`,
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed: true,
			},
			"email": schema.StringAttribute{
				MarkdownDescription: "Teammate's email",
				Required:            true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"username": schema.StringAttribute{
				MarkdownDescription: "Teammate's username",
				Computed:            true,
			},
			"is_admin": schema.BoolAttribute{
				MarkdownDescription: "Set to true if teammate has admin privileges.",
				Optional:            true,
				Computed:            true,
				Default:             booldefault.StaticBool(false),
				Validators: []validator.Bool{
					boolvalidator.ConflictsWith(
						path.MatchRelative().AtParent().AtName("subuser_access"),
						path.MatchRelative().AtParent().AtName("scopes"),
					),
				},
			},
			"scopes": schema.SetAttribute{
				ElementType:         types.StringType,
				MarkdownDescription: "Add or remove permissions from a Teammate using this scopes property. See [Teammate Permissions](https://www.twilio.com/docs/sendgrid/ui/account-and-settings/teammate-permissions) for a complete list of available scopes. You should not include this propety in the request when setting the `is_admin` property to `true` or `subuser_access` property to a list of subuser accesses. The following Scopes are set automatically by SendGrid, so they cannot be set manually:" + flex.QuoteAndJoin(autoScopes),
				Optional:            true,
				Validators: []validator.Set{
					setvalidator.ConflictsWith(
						path.MatchRelative().AtParent().AtName("subuser_access"),
						path.MatchRelative().AtParent().AtName("is_admin"),
					),
				},
			},
			"first_name": schema.StringAttribute{
				MarkdownDescription: "Teammate's first name",
				Required:            true,
			},
			"last_name": schema.StringAttribute{
				MarkdownDescription: "Teammate's last name",
				Required:            true,
			},
			"subuser_access": schema.ListNestedAttribute{
				Optional:            true,
				MarkdownDescription: "Specify which Subusers the Teammate may access and act on behalf of.",
				Validators: []validator.List{
					listvalidator.ConflictsWith(
						path.MatchRelative().AtParent().AtName("scopes"),
						path.MatchRelative().AtParent().AtName("is_admin"),
					),
				},
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"id": schema.Int64Attribute{
							MarkdownDescription: "Set this property to the ID of a Subuser to which the Teammate should have access.",
							Required:            true,
						},
						"permission_type": schema.StringAttribute{
							MarkdownDescription: "Grant the level of access the Teammate should have to the specified Subuser with this property. This property value may be either `admin` or `restricted`. When set to `restricted`, the Teammate has only the permissions assigned in the `scopes` property.",
							Required:            true,
							Validators: []validator.String{
								stringvalidator.OneOf("admin", "restricted"),
							},
						},
						"scopes": schema.SetAttribute{
							ElementType:         types.StringType,
							Optional:            true,
							MarkdownDescription: "Add or remove permissions that the Teammate can access on behalf of the Subuser. See [Teammate Permissions](https://www.twilio.com/docs/sendgrid/ui/account-and-settings/teammate-permissions) for a complete list of available scopes. You should not include this property in the request when the `permission_type` property is set to `admin` — administrators have full access to the specified Subuser. `sender_verification_legacy` is not valid here even though SendGrid assigns it automatically at the parent account level: including it makes SendGrid discard the whole `subuser_access` block without reporting an error, creating the Teammate with default scopes only. SendGrid also assigns a baseline of read scopes (e.g. `mail_settings.read`, `stats.read`) to every subuser access entry on its own; scopes not declared here are treated as unmanaged and are not tracked in state, so they do not show up as a diff. This is a heuristic, not something the SendGrid API reports directly: the API has no way to tell an auto-assigned scope apart from one a human added outside Terraform, so any scope added out of band that is not part of the baseline is treated as unmanaged too and will not show up as drift.",
							Validators: []validator.Set{
								setvalidator.ValueStringsAre(
									stringNoneOf(subuserAccessInvalidScopeReason, "sender_verification_legacy"),
								),
							},
						},
					},
				},
			},
		},
	}
}

func (r *ssoTeammateResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}

	pd, ok := providerDataFrom(req.ProviderData)

	if !ok {
		resp.Diagnostics.AddError(
			"Unexpected Resource Configure Type",
			fmt.Sprintf("Expected *providerData, got: %T. Please report this issue to the provider developers.", req.ProviderData),
		)

		return
	}

	r.client = pd.client
	r.teammates = pd.teammates
}

func (r *ssoTeammateResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var data ssoTeammateResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// adminitors have all scopes, so we don't need to set them.
	if data.IsAdmin.ValueBool() && len(data.Scopes) > 0 {
		resp.Diagnostics.AddError(
			"Creating SSO teammate",
			"Unable to create SSO teammate, scopes must be empty for administors",
		)
		return
	}

	var dataScopes []types.String
	var scopes []string
	for _, s := range data.Scopes {
		// If scopes automatically added by SendGrid is specified, the process should fail.
		if slices.Contains(autoScopes, s.ValueString()) {
			resp.Diagnostics.AddError(
				"Creating SSO teammate",
				fmt.Sprintf(
					"Unable to create SSO teammate, got error: scopes automatically by SendGrid and cannot be manually assigned: %s",
					strings.Join(autoScopes, ", "),
				),
			)
			return
		}
		scopes = append(scopes, s.ValueString())
		dataScopes = append(dataScopes, s)
	}

	input := &sendgrid.InputCreateSSOTeammate{
		Email:                      data.Email.ValueString(),
		FirstName:                  data.FirstName.ValueString(),
		LastName:                   data.LastName.ValueString(),
		IsAdmin:                    data.IsAdmin.ValueBool(),
		HasRestrictedSubuserAccess: len(data.SubuserAccess) > 0,
		SubuserAccess:              toInputSubuserAccessArray(data.SubuserAccess),
		Scopes:                     scopes,
	}

	o, err := r.client.CreateSSOTeammate(context.TODO(), input)
	if err != nil {
		resp.Diagnostics.AddError(
			"Creating SSO teammate",
			fmt.Sprintf("Unable to invite SSO teammate, got error: %s", err),
		)
		return
	}
	r.teammates.invalidate()

	// NOTE: The creation API answers 201 with subuser_access omitted when it discarded the value, so
	//       an empty response here means the teammate was created without the requested access.
	//       Report that instead of recording the resource as if the request had been applied.
	if !o.IsAdmin && len(data.SubuserAccess) > 0 && len(o.SubuserAccess) == 0 {
		// NOTE: The teammate exists in SendGrid at this point. Save it before reporting the error so
		//       Terraform tracks it as tainted and replaces it on the next apply, rather than failing
		//       on a duplicate that has to be deleted or imported by hand.
		resp.Diagnostics.Append(resp.State.Set(ctx, &ssoTeammateResourceModel{
			ID:        types.StringValue(o.Email),
			Email:     types.StringValue(o.Email),
			IsAdmin:   types.BoolValue(o.IsAdmin),
			FirstName: types.StringValue(o.FirstName),
			LastName:  types.StringValue(o.LastName),
			Username:  types.StringValue(o.Email),
		})...)
		resp.Diagnostics.AddError(
			"Creating SSO teammate",
			fmt.Sprintf(
				"SendGrid created teammate %s but did not apply the requested subuser_access. It "+
					"does this without reporting an error when subuser_access contains a scope that "+
					"is not valid for a subuser, and the teammate is left holding default scopes "+
					"only. Check the scopes listed in subuser_access and apply again.",
				o.Email,
			),
		)
		return
	}

	// NOTE: The creation API normalizes the subuser access it echoes back, sorting the scopes and
	//       omitting them altogether for admin entries, so the echo cannot be stored as-is. Adopt the
	//       planned value, which the check above has confirmed SendGrid applied. Drift against
	//       SendGrid is still detected by the next Read.
	saArray := data.SubuserAccess
	// NOTE: The teammate read API returns subuser access with admin permissions to all subusers when the user is admin,
	//       causing a discrepancy with the subuser access specified in the resource and resulting in an error.
	if o.IsAdmin {
		saArray = nil
	}

	data = ssoTeammateResourceModel{
		ID:        types.StringValue(o.Email),
		Email:     types.StringValue(o.Email),
		IsAdmin:   types.BoolValue(o.IsAdmin),
		FirstName: types.StringValue(o.FirstName),
		LastName:  types.StringValue(o.LastName),
		Username:  types.StringValue(o.Email),

		// NOTE: The SSO teammate creation API returns an empty value for scopes,
		//       causing a discrepancy with the scopes specified in the resource and resulting in an error.
		//       To avoid this issue, we will adopt the specified scopes as-is.
		Scopes:        dataScopes,
		SubuserAccess: saArray,
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
}

func (r *ssoTeammateResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var data ssoTeammateResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	email := data.Email.ValueString()

	o, err := r.client.GetTeammate(ctx, email)
	if err != nil {
		resp.Diagnostics.AddError(
			"Reading SSO teammate",
			fmt.Sprintf("Unable to read SSO teammate, got error: %s", err),
		)
		return
	}

	sa, skipped, err := r.getTeammateSubuserAccess(ctx, email, len(data.SubuserAccess) > 0)

	if err != nil {
		resp.Diagnostics.AddError(
			"Reading SSO teammate subuser access",
			fmt.Sprintf("Unable to read SSO teammate subuser access, got error: %s", err),
		)
		return
	}
	if skipped {
		summary, detail := subuserAccessSkippedWarning(email)
		tflog.Warn(ctx, summary+": "+detail)
	}

	scopes := []types.String{}
	// admin users have all scopes, so we don't need to set them.
	if !o.IsAdmin {
		for _, s := range o.Scopes {
			// Automatically assigned scopes in SendGrid are not managed.
			if slices.Contains(autoScopes, s) {
				continue
			}
			scopes = append(scopes, types.StringValue(s))
		}
	}
	saArray := filterUndeclaredSubuserAccessScopes(data.SubuserAccess, fromSendgridSubuserAccessArray(sa.SubuserAccess))

	// NOTE: The teammate read API returns scopes even if the subuser access is set,
	//       causing a discrepancy with the scopes specified in the resource and resulting in an error.
	if len(sa.SubuserAccess) > 0 {
		scopes = nil
	}
	// NOTE: The teammate read API returns subuser access with admin permissions to all subusers when the user is admin,
	//       causing a discrepancy with the subuser access specified in the resource and resulting in an error.
	if o.IsAdmin {
		saArray = nil
		scopes = nil
	}

	data = ssoTeammateResourceModel{
		ID:            types.StringValue(o.Email),
		Email:         types.StringValue(o.Email),
		IsAdmin:       types.BoolValue(o.IsAdmin),
		Username:      types.StringValue(o.Username),
		FirstName:     types.StringValue(o.FirstName),
		LastName:      types.StringValue(o.LastName),
		Scopes:        scopes,
		SubuserAccess: saArray,
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
}

func (r *ssoTeammateResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var data, state ssoTeammateResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &data)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// adminitors have all scopes, so we don't need to set them.
	if data.IsAdmin.ValueBool() && len(data.Scopes) > 0 {
		resp.Diagnostics.AddError(
			"Updating SSO teammate",
			"Unable to update SSO teammate, scopes must be empty for administors",
		)
		return
	}

	email := data.Email.ValueString()

	scopes := []string{}
	for _, s := range data.Scopes {
		// If scopes automatically added by SendGrid is specified, the process should fail.
		if slices.Contains(autoScopes, s.ValueString()) {
			resp.Diagnostics.AddError(
				"Updating SSO teammate",
				fmt.Sprintf(
					"Unable to update SSO teammate, got error: scopes automatically by SendGrid and cannot be manually assigned: %s",
					strings.Join(autoScopes, ", "),
				),
			)
			return
		}
		scopes = append(scopes, s.ValueString())
	}

	o, err := r.client.UpdateSSOTeammate(ctx, email, &sendgrid.InputUpdateSSOTeammate{
		IsAdmin:                    data.IsAdmin.ValueBool(),
		Scopes:                     scopes,
		FirstName:                  data.FirstName.ValueString(),
		LastName:                   data.LastName.ValueString(),
		HasRestrictedSubuserAccess: len(data.SubuserAccess) > 0,
		SubuserAccess:              toInputSubuserAccessArray(data.SubuserAccess),
	})
	if err != nil {
		resp.Diagnostics.AddError(
			"Updating SSO teammate",
			fmt.Sprintf("Unable to update SSO teammate, got error: %s", err),
		)
		return
	}
	r.teammates.invalidate()

	scopesSet := []types.String{}
	for _, s := range o.Scopes {
		// If scopes automatically added by SendGrid is specified, the process should fail.
		if slices.Contains(autoScopes, s) {
			continue
		}
		scopesSet = append(scopesSet, types.StringValue(s))
	}
	saArray := fromOutputSubuserAccessArray(o.SubuserAccess)

	// NOTE: The teammate read API returns scopes even if the subuser access is set,
	//       causing a discrepancy with the scopes specified in the resource and resulting in an error.
	if len(o.SubuserAccess) > 0 {
		scopesSet = nil
	}
	// NOTE: The teammate read API returns subuser access with admin permissions to all subusers when the user is admin,
	//       causing a discrepancy with the subuser access specified in the resource and resulting in an error.
	if o.IsAdmin {
		saArray = nil
		scopesSet = nil
	}

	data = ssoTeammateResourceModel{
		ID:            types.StringValue(o.Email),
		Email:         types.StringValue(o.Email),
		IsAdmin:       types.BoolValue(o.IsAdmin),
		Username:      types.StringValue(o.Username),
		Scopes:        scopesSet,
		FirstName:     types.StringValue(o.FirstName),
		LastName:      types.StringValue(o.LastName),
		SubuserAccess: saArray,
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
}

func (r *ssoTeammateResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var data ssoTeammateResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	email := data.Email.ValueString()

	err := r.client.DeleteTeammate(ctx, email)
	if err != nil {
		resp.Diagnostics.AddError(
			"Deleting SSO teammate",
			fmt.Sprintf(
				"Could not delete SSO teammate %s, unexpected error: %s",
				email,
				err,
			),
		)
		return
	}
	r.teammates.invalidate()
}

func (r *ssoTeammateResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	var data ssoTeammateResourceModel

	email := req.ID

	resource.ImportStatePassthroughID(ctx, path.Root("email"), req, resp)

	teammate, err := r.client.GetTeammate(ctx, email)
	if err != nil {
		resp.Diagnostics.AddError(
			"Importing SSO teammate",
			fmt.Sprintf("Unable to read SSO teammate, got error: %s", err),
		)
		return
	}

	sa, skipped, err := r.getTeammateSubuserAccess(ctx, email, false)

	if err != nil {
		resp.Diagnostics.AddError(
			"Reading SSO teammate subuser access",
			fmt.Sprintf("Unable to read SSO teammate subuser access, got error: %s", err),
		)
		return
	}
	if skipped {
		resp.Diagnostics.AddWarning(subuserAccessSkippedWarning(email))
	}

	scopes := []types.String{}
	for _, s := range teammate.Scopes {
		if slices.Contains(autoScopes, s) {
			continue
		}
		scopes = append(scopes, types.StringValue(s))
	}
	saArray := fromSendgridSubuserAccessArray(sa.SubuserAccess)

	// NOTE: The teammate read API returns scopes even if the subuser access is set,
	//       causing a discrepancy with the scopes specified in the resource and resulting in an error.
	if len(sa.SubuserAccess) > 0 {
		scopes = nil
	}
	// NOTE: The teammate read API returns subuser access with admin permissions to all subusers when the user is admin,
	//       causing a discrepancy with the subuser access specified in the resource and resulting in an error.
	if teammate.IsAdmin {
		saArray = nil
	}

	data = ssoTeammateResourceModel{
		ID:            types.StringValue(teammate.Email),
		Email:         types.StringValue(teammate.Email),
		IsAdmin:       types.BoolValue(teammate.IsAdmin),
		Username:      types.StringValue(teammate.Username),
		Scopes:        scopes,
		FirstName:     types.StringValue(teammate.FirstName),
		LastName:      types.StringValue(teammate.LastName),
		SubuserAccess: saArray,
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
}
