// Generated from api/openapi.yaml. Run npm run generate:sdk.
export interface paths {
    "/v1/projects/{project_id}/functions": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        /**
         * List project functions
         * @description Requires function.manage. Returns function metadata and the active revision ID; artifact bytes are never returned.
         */
        get: operations["listFunctions"];
        put?: never;
        /**
         * Create a function with its first immutable revision
         * @description Requires function.manage and recent password verification. Artifact is base64 encoded in JSON and capped at 700 KiB decoded. Metadata validation does not enable or execute the module. Invocation remains unavailable pending isolation review.
         */
        post: operations["createFunction"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/functions/{function_id}/revisions": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        /**
         * List immutable function revision metadata
         * @description Requires function.manage. Artifacts and executable bytes are never returned.
         */
        get: operations["listFunctionRevisions"];
        put?: never;
        /**
         * Add a new immutable function revision
         * @description Requires function.manage and recent password verification. Artifact is base64 encoded and capped at 700 KiB decoded. A revision is not activated automatically.
         */
        post: operations["addFunctionRevision"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/functions/{function_id}/activate": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /**
         * Activate or roll back to an immutable function revision
         * @description Requires function.manage and recent password verification. This changes metadata atomically; it does not enable invocation.
         */
        post: operations["setActiveFunctionRevision"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/secrets": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        /**
         * List project secret metadata
         * @description Returns secret names, IDs, versions, and timestamps only. Encrypted values and plaintext are never returned. Requires secret.manage.
         */
        get: operations["listSecrets"];
        put?: never;
        /**
         * Create a project secret
         * @description Requires secret.manage and recent password verification. The request value is encrypted before persistence and is not returned or logged.
         */
        post: operations["createSecret"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/secrets/{secret_id}/versions": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        /**
         * Add an immutable secret value version
         * @description Requires secret.manage and recent password verification. The new value is encrypted before persistence and is not returned or logged.
         */
        put: operations["createSecretVersion"];
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/secrets/{secret_id}": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post?: never;
        /**
         * Revoke a project secret
         * @description Requires secret.manage and recent password verification. Revocation hides metadata and prevents future value versions; encrypted historical versions remain stored for retention and audit.
         */
        delete: operations["revokeSecret"];
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/realtime/tickets": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /**
         * Create a short-lived single-use WebSocket ticket
         * @description The returned ticket is a credential. Send it only as the nucleus.auth.<ticket> WebSocket subprotocol; never place it in a URL or log it.
         */
        post: operations["createRealtimeTicket"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/health/live": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        /** Liveness probe */
        get: operations["getLiveness"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/health/ready": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        /** Readiness probe */
        get: operations["getReadiness"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/metrics": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        /**
         * Read aggregate Prometheus metrics
         * @description Requires an authenticated platform operator. Labels are bounded and omit project IDs, identities, paths, payloads, and credentials.
         */
        get: operations["getOperatorMetrics"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/auth/login": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /** Authenticate a verified project user */
        post: operations["login"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/auth/refresh": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /** Rotate a project refresh credential */
        post: operations["refresh"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/auth/logout": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /** Revoke the user's own session in its original project, including after membership removal */
        post: operations["logout"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/auth/me": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        /** Read the current project identity */
        get: operations["getMe"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/collections": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        /** List authorized collections */
        get: operations["listCollections"];
        put?: never;
        /** Create a collection */
        post: operations["createCollection"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/collections/{id}/records": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        /** List authorized records */
        get: operations["listRecords"];
        put?: never;
        /** Create a record */
        post: operations["createRecord"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/collections/{id}/records/{record_id}": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        /** Read a record */
        get: operations["getRecord"];
        put?: never;
        post?: never;
        /** Delete a record */
        delete: operations["deleteRecord"];
        options?: never;
        head?: never;
        /** Update a record */
        patch: operations["updateRecord"];
        trace?: never;
    };
    "/v1/projects/{project_id}/buckets": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["listBuckets"];
        put?: never;
        post: operations["createBucket"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/buckets/{bucket_id}/uploads": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["uploadObject"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/buckets/{bucket_id}/objects": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["listObjects"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/buckets/{bucket_id}/objects/{object_id}": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["downloadObject"];
        put?: never;
        post?: never;
        delete: operations["deleteObject"];
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/buckets/{bucket_id}/objects/{object_id}/download-url": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["createDownloadURL"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/storage/signed/{token}": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        /** @description Redeem a short-lived signed capability. Do not send cookies or Authorization credentials. */
        get: operations["downloadSignedObject"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/buckets/{bucket_id}/policies": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["listBucketPolicies"];
        put: operations["replaceBucketPolicies"];
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/auth/operator/login": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["operatorLogin"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/auth/operator/refresh": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["operatorRefresh"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/auth/operator/login/complete": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["completeOperatorLogin"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/auth/operator/enrollment/begin": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["beginOperatorEnrollment"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/auth/operator/enrollment/confirm": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["confirmOperatorEnrollment"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/auth/operator/recovery-codes/regenerate": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["regenerateOperatorRecoveryCodes"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/auth/browser/operator/session": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /** @description Supply a pre-authentication login cookie, or a stale session cookie pair, and its matching CSRF header. A current renewable session must sign out first. */
        post: operations["browserOperatorLogin"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/auth/browser/operator/enrollment/begin": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /** @description Supply a pre-authentication login cookie, or a stale session cookie pair, and its matching CSRF header. A current renewable session must sign out first. */
        post: operations["browserBeginOperatorEnrollment"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/auth/browser/operator/session/complete": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /** @description Supply a pre-authentication login cookie, or a stale session cookie pair, and its matching CSRF header. A current renewable session must sign out first. */
        post: operations["browserCompleteOperatorLogin"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/auth/browser/operator/enrollment/confirm": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /** @description Supply a pre-authentication login cookie, or a stale session cookie pair, and its matching CSRF header. A current renewable session must sign out first. */
        post: operations["browserConfirmOperatorEnrollment"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/auth/browser/operator/recovery-codes/regenerate": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["regenerateBrowserOperatorRecoveryCodes"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/auth/operator/me": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["operatorGetMe"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/auth/operator/logout": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["operatorLogout"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/auth/operator/step-up": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["operatorStepUp"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/auth/step-up": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["userStepUp"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/auth/browser/csrf": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["getBrowserCSRF"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/auth/browser/operator/refresh": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["browserOperatorRefresh"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/auth/browser/operator/logout": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["browserOperatorLogout"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/auth/browser/operator/step-up": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["browserOperatorStepUp"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/auth/browser/session": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        /** @description Supply a pre-authentication login cookie, or a stale session cookie pair, and its matching CSRF header. A current renewable session must sign out first. */
        post: operations["browserUserLogin"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/auth/browser/session/refresh": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["browserUserRefresh"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/auth/browser/session/logout": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["browserUserLogout"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/auth/browser/session/step-up": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["browserUserStepUp"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["listProjects"];
        put?: never;
        post: operations["createProject"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/adopt-starter": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["adoptStarter"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/users": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["listUsers"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/invitations": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["inviteUser"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/auth/invitations/complete": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["completeInvitation"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/users/{user_id}/disable": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["disableUser"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/memberships": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["listMemberships"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/memberships/grant": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["grantRole"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/memberships/revoke": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["revokeRole"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/sessions": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["listSessions"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/sessions/{session_id}/revoke": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["revokeSession"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/collections/{id}/policies/{action}": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["listPolicies"];
        put: operations["replacePolicy"];
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/collections/{id}/policies/{action}/preview": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get?: never;
        put?: never;
        post: operations["previewPolicy"];
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/projects/{project_id}/audit": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["listProjectAudit"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
    "/v1/audit": {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        get: operations["listPlatformAudit"];
        put?: never;
        post?: never;
        delete?: never;
        options?: never;
        head?: never;
        patch?: never;
        trace?: never;
    };
}
export type webhooks = Record<string, never>;
export interface components {
    schemas: {
        Function: {
            /** Format: uuid */
            id: string;
            project_id: string;
            name: string;
            /** Format: uuid */
            active_revision_id?: string;
            /** Format: date-time */
            created_at: string;
            /** Format: date-time */
            updated_at: string;
        };
        FunctionPage: {
            items: components["schemas"]["Function"][];
        };
        FunctionManifest: {
            /** @constant */
            abi_version: 1;
            entrypoint: string;
            capabilities: string[];
        };
        FunctionRevision: {
            /** Format: uuid */
            id: string;
            /** Format: uuid */
            function_id: string;
            version: number;
            artifact_digest: string;
            manifest: components["schemas"]["FunctionManifest"];
            /** Format: date-time */
            created_at: string;
        };
        FunctionRevisionPage: {
            items: components["schemas"]["FunctionRevision"][];
        };
        CreateFunction: {
            name: string;
            /**
             * Format: byte
             * @description Base64 encoded WebAssembly module
             */
            artifact: string;
            manifest: components["schemas"]["FunctionManifest"];
        };
        CreateFunctionRevision: {
            /**
             * Format: byte
             * @description Base64 encoded WebAssembly module
             */
            artifact: string;
            manifest: components["schemas"]["FunctionManifest"];
        };
        SetActiveFunctionRevision: {
            /** Format: uuid */
            revision_id: string;
        };
        SecretMetadata: {
            /** Format: uuid */
            id: string;
            project_id: string;
            name: string;
            active_version: number;
            /** Format: date-time */
            created_at: string;
            /** Format: date-time */
            updated_at: string;
        };
        SecretPage: {
            items: components["schemas"]["SecretMetadata"][];
            next_cursor: string | null;
        };
        CreateSecret: {
            name: string;
            value: string;
        };
        SecretValue: {
            value: string;
        };
        RealtimeTicket: {
            /** @description Single-use base64url credential; do not store or log. */
            ticket: string;
            /** Format: date-time */
            expires_at: string;
        };
        RequestError: {
            /** @description Stable machine-readable error code. Current values include INVALID_ARGUMENT, UNAUTHENTICATED, MFA_REQUIRED, MFA_CHALLENGE_INVALID, PERMISSION_DENIED, STEP_UP_REQUIRED, NOT_FOUND, ABORTED, RESOURCE_EXHAUSTED, and UNAVAILABLE. Clients must tolerate unknown future codes. */
            code: string;
            message: string;
            /** Format: uuid */
            request_id: string;
        };
        Error: {
            /** @description Stable machine-readable error code. Current values include INVALID_ARGUMENT, UNAUTHENTICATED, MFA_REQUIRED, MFA_CHALLENGE_INVALID, PERMISSION_DENIED, STEP_UP_REQUIRED, NOT_FOUND, ABORTED, RESOURCE_EXHAUSTED, and UNAVAILABLE. Clients must tolerate unknown future codes. */
            code: string;
            message: string;
            /** Format: uuid */
            request_id: string;
        };
        Login: {
            email: string;
            password: string;
        };
        Refresh: {
            refresh_token: string;
        };
        Credentials: {
            access_token: string;
            refresh_token: string;
            /** Format: date-time */
            access_expires_at: string;
            /** Format: date-time */
            refresh_expires_at: string;
            /** @constant */
            token_type: "Bearer";
        };
        Identity: {
            principal_id: string;
            /** @enum {string} */
            principal_type: "operator" | "user";
            project_id: string;
            role_ids: string[];
        };
        Field: {
            /** @enum {string} */
            type: "string" | "integer" | "decimal" | "boolean" | "timestamp" | "uuid" | "json" | "reference";
            required?: boolean;
            nullable?: boolean;
            default?: unknown;
            precision?: number;
            scale?: number;
            reference_collection?: string;
            min_length?: number;
            max_length?: number;
            minimum?: unknown;
            maximum?: unknown;
            enum?: unknown[];
        };
        Index: {
            name: string;
            fields: string[];
            /** @description SQLite stores this declaration as metadata and does not enforce uniqueness for record values. */
            unique?: boolean;
        };
        /** @description Maximum 32768 UTF-8 bytes. The service validates field-specific constraints and index definitions. */
        CollectionSchema: {
            fields: {
                [key: string]: components["schemas"]["Field"];
            };
            indexes?: components["schemas"]["Index"][];
        };
        CreateCollection: {
            /** @description Trimmed Unicode collection name without NUL characters. */
            name: string;
            schema: components["schemas"]["CollectionSchema"];
        };
        Collection: {
            id: string;
            project_id: string;
            name: string;
            schema: components["schemas"]["CollectionSchema"];
            schema_version: number;
            /** Format: date-time */
            created_at: string;
        };
        RecordData: {
            data: {
                [key: string]: unknown;
            };
        };
        Record: {
            id: string;
            project_id: string;
            collection_id: string;
            data: {
                [key: string]: unknown;
            };
            version: number;
            /** Format: date-time */
            created_at: string;
            /** Format: date-time */
            updated_at: string;
        };
        CollectionPage: {
            items: components["schemas"]["Collection"][];
            next_cursor: string | null;
        };
        RecordPage: {
            items: components["schemas"]["Record"][];
            next_cursor: string | null;
        };
        FilterValue: components["schemas"]["FilterString"] | components["schemas"]["FilterInteger"] | components["schemas"]["FilterBoolean"];
        FilterString: {
            /** @constant */
            kind: "string";
            /**
             * Format: nucleus-filter-string
             * @description At most 1024 UTF-8 bytes after JSON decoding. Multibyte characters count toward the byte limit.
             */
            string: string;
        };
        FilterInteger: {
            /** @constant */
            kind: "integer";
            /** Format: int64 */
            integer: number;
        };
        FilterBoolean: {
            /** @constant */
            kind: "boolean";
            boolean: boolean;
        };
        FilterField: string;
        /** @description At most 64 nodes, depth 8 and 16384 UTF-8 bytes. Fields must be declared and filterable in this collection. Comparison and membership operands must match the field's scalar type. Timestamp fields accept RFC3339 string literals and compare instants. Other ordered comparisons accept strings or integers. */
        Filter: {
            /** @enum {unknown} */
            op: "true" | "false";
        } | {
            /** @enum {unknown} */
            op: "and" | "or";
            children: components["schemas"]["Filter"][];
        } | {
            /** @constant */
            op: "not";
            children: components["schemas"]["Filter"][];
        } | ({
            /** @enum {unknown} */
            op: "eq" | "neq" | "gt" | "gte" | "lt" | "lte";
            field: components["schemas"]["FilterField"];
            value?: components["schemas"]["FilterValue"];
            compare_field?: components["schemas"]["FilterField"];
        } & (unknown | unknown)) | {
            /** @constant */
            op: "in";
            field: components["schemas"]["FilterField"];
            values: unknown[] & (unknown | unknown | unknown);
        };
        Bucket: {
            id: string;
            project_id: string;
            name: string;
            quota_bytes: number;
            policy_version: number;
            /** Format: date-time */
            created_at: string;
        };
        Object: {
            id: string;
            project_id: string;
            bucket_id: string;
            object_key: string;
            size: number;
            sha256: string;
            /** @constant */
            content_type: "application/octet-stream";
            /** Format: date-time */
            created_at: string;
        };
        BucketPage: {
            items: components["schemas"]["Bucket"][];
            next_cursor: string | null;
        };
        ObjectPage: {
            items: components["schemas"]["Object"][];
            next_cursor: string | null;
        };
        NewBucket: {
            name: string;
        };
        DownloadURL: {
            /** Format: uri */
            url: string;
        };
        BucketPolicyRule: {
            /** @enum {unknown} */
            action: "object.create" | "object.read" | "object.delete";
            /** @enum {unknown} */
            effect: "allow" | "deny";
            expression: {
                op: string;
            } & {
                [key: string]: unknown;
            };
        };
        BucketPolicySet: {
            version: number;
            rules: components["schemas"]["BucketPolicyRule"][];
        };
        ReplaceBucketPolicies: {
            expected_version: number;
            rules: components["schemas"]["BucketPolicyRule"][];
        };
        PasswordProof: {
            password: string;
        };
        OperatorPasswordProof: {
            password?: string;
            code?: string;
        };
        OperatorLoginChallenge: {
            challenge_token: string;
            /** Format: date-time */
            challenge_expires_at: string;
            enrollment_required: boolean;
        };
        BrowserOperatorChallenge: {
            /** Format: date-time */
            challenge_expires_at: string;
            enrollment_required: boolean;
        };
        OperatorLoginResult: components["schemas"]["Credentials"] | components["schemas"]["OperatorLoginChallenge"];
        BrowserOperatorLoginResult: {
            /** Format: date-time */
            challenge_expires_at: string;
            enrollment_required: boolean;
        };
        OperatorLoginCompletion: {
            challenge_token: string;
            code: string;
        };
        OperatorChallenge: {
            challenge_token: string;
        };
        OperatorEmptyRequest: Record<string, never>;
        OperatorMFACode: {
            code: string;
        };
        OperatorStepUpWithMFA: {
            password: string;
            code: string;
        };
        OperatorEnrollmentConfirmation: components["schemas"]["OperatorMFACode"] | components["schemas"]["OperatorLoginCompletion"];
        OperatorProvisioning: {
            /** Format: uri */
            provisioning_uri: string;
        };
        OperatorRecoveryCodes: {
            recovery_codes: string[];
        };
        BrowserEnrollmentResult: {
            csrf_token: string;
            session_id: string;
            /** Format: date-time */
            access_expires_at: string;
            /** Format: date-time */
            refresh_expires_at: string;
            recovery_codes: string[];
        };
        OperatorEnrollmentResult: {
            access_token: string;
            refresh_token: string;
            /** Format: date-time */
            access_expires_at: string;
            /** Format: date-time */
            refresh_expires_at: string;
            /** @constant */
            token_type: "Bearer";
            recovery_codes: string[];
        };
        SessionCSRF: {
            csrf_token: string;
            session_id?: string;
            project_id?: string;
            access_current: boolean;
            recent_password: boolean;
        };
        BrowserSession: {
            session_id: string;
            csrf_token: string;
            /** Format: date-time */
            access_expires_at: string;
            /** Format: date-time */
            refresh_expires_at: string;
        };
        OperatorIdentity: {
            /** @constant */
            principal_type: "operator";
            principal_id: string;
            /** @enum {unknown} */
            platform_role: "operator" | "auditor";
        };
        NewProject: {
            name: string;
            slug: string;
        };
        ProjectInfo: {
            id: string;
            name: string;
            slug: string;
            status: string;
            /** Format: date-time */
            created_at: string;
        };
        ProjectPage: {
            items: components["schemas"]["ProjectInfo"][];
            next_cursor: string | null;
        };
        ProjectUser: {
            id: string;
            email: string;
            status: string;
            /** Format: date-time */
            created_at: string;
            /** Format: date-time */
            verified_at: string | null;
        };
        UserPage: {
            items: components["schemas"]["ProjectUser"][];
            next_cursor: string | null;
        };
        InviteUser: {
            email: string;
        };
        Invitation: {
            user_id: string;
            /** Format: uri */
            verification_url: string;
            /** Format: date-time */
            expires_at: string;
        };
        CompleteInvitation: {
            token: string;
            password: string;
        };
        RoleChange: {
            principal_type: string;
            principal_id: string;
            role_name: string;
        };
        Membership: {
            principal_type: string;
            principal_id: string;
            role_name: string;
            /** Format: date-time */
            created_at: string;
        };
        MembershipPage: {
            items: components["schemas"]["Membership"][];
            next_cursor: string | null;
        };
        ProjectSession: {
            id: string;
            user_id: string;
            /** Format: date-time */
            created_at: string;
            /** Format: date-time */
            access_expires_at: string;
            /** Format: date-time */
            expires_at: string;
            /** Format: date-time */
            revoked_at: string | null;
        };
        SessionPage: {
            items: components["schemas"]["ProjectSession"][];
            next_cursor: string | null;
        };
        PolicyRule: {
            /** @enum {unknown} */
            effect: "allow" | "deny";
            expression: {
                op: string;
            };
        };
        InheritedPolicyRule: {
            /** @enum {unknown} */
            effect: "allow" | "deny";
            expression: {
                op: string;
            };
            /** @enum {unknown} */
            scope: "project" | "record";
            resource_id?: string;
            version: number;
        };
        PolicySet: {
            /** @enum {unknown} */
            action: "record.read" | "record.write" | "record.delete";
            version: number;
            rules: components["schemas"]["PolicyRule"][];
            inherited_rules?: components["schemas"]["InheritedPolicyRule"][];
        };
        ReplacePolicy: {
            expected_version: number;
            rules: components["schemas"]["PolicyRule"][];
        };
        PolicySample: {
            expression: {
                op: string;
            };
            sample_data: Record<string, never>;
        };
        PolicyPreview: {
            matches: boolean;
        };
        AuditEvent: {
            id: string;
            project_id?: string;
            actor_type?: string;
            actor_id?: string;
            action: string;
            target_type: string;
            target_id: string;
            outcome: string;
            request_id: string;
            /** Format: date-time */
            created_at: string;
        };
        AuditPage: {
            items: components["schemas"]["AuditEvent"][];
            next_cursor: string | null;
        };
        AdminDeniedError: {
            /** @enum {string} */
            code: "PERMISSION_DENIED" | "STEP_UP_REQUIRED";
            message: string;
            /** Format: uuid */
            request_id: string;
        };
    };
    responses: {
        /** @description INVALID_ARGUMENT. Malformed input, cursor, precondition or filter. */
        BadRequest: {
            headers: {
                [name: string]: unknown;
            };
            content: {
                "application/json": components["schemas"]["RequestError"];
            };
        };
        /** @description UNAUTHENTICATED. Credentials are absent or invalid. */
        Unauthenticated: {
            headers: {
                [name: string]: unknown;
            };
            content: {
                "application/json": components["schemas"]["RequestError"];
            };
        };
        /** @description PERMISSION_DENIED. The operation is denied by policy. */
        Denied: {
            headers: {
                [name: string]: unknown;
            };
            content: {
                "application/json": components["schemas"]["RequestError"];
            };
        };
        /** @description The server requires recent session proof or denies the administrative action. */
        AdminDenied: {
            headers: {
                [name: string]: unknown;
            };
            content: {
                "application/json": components["schemas"]["AdminDeniedError"];
            };
        };
        /** @description NOT_FOUND. Resource is absent or concealed. */
        NotFound: {
            headers: {
                [name: string]: unknown;
            };
            content: {
                "application/json": components["schemas"]["RequestError"];
            };
        };
        /** @description ABORTED. A uniqueness or referential constraint prevents the operation. */
        Conflict: {
            headers: {
                [name: string]: unknown;
            };
            content: {
                "application/json": components["schemas"]["RequestError"];
            };
        };
        /** @description ABORTED. The record version has changed. */
        Stale: {
            headers: {
                [name: string]: unknown;
            };
            content: {
                "application/json": components["schemas"]["RequestError"];
            };
        };
        /** @description RESOURCE_EXHAUSTED. Body exceeds limits.request_bytes. */
        TooLarge: {
            headers: {
                [name: string]: unknown;
            };
            content: {
                "application/json": components["schemas"]["RequestError"];
            };
        };
        /** @description RESOURCE_EXHAUSTED. Login or refresh attempt limit, or tracked source limit reached. */
        Limited: {
            headers: {
                [name: string]: unknown;
            };
            content: {
                "application/json": components["schemas"]["RequestError"];
            };
        };
        /** @description UNAVAILABLE. Service or dependency is unavailable. */
        Unavailable: {
            headers: {
                [name: string]: unknown;
            };
            content: {
                "application/json": components["schemas"]["RequestError"];
            };
        };
    };
    parameters: {
        /** @description When using browser cookies this optional header restricts the response to that current session. */
        BrowserSessionID: string;
        /** @description Required for cookie mutations. */
        BrowserOrigin: string;
        /** @description Required for cookie mutations. */
        BrowserCSRF: string;
        /** @description Opaque project identifier. */
        Project: string;
        /** @description Opaque collection identifier. */
        Collection: string;
        /** @description Opaque record identifier. */
        Record: string;
        /** @description Maximum items requested. Values above 200 are capped at 200. */
        Limit: number;
        /** @description Encrypted and authenticated continuation bound to this project, principal, path, filter and effective limit. Expires after 15 minutes and on restart. */
        Cursor: string;
        /** @description Unpadded base64url encoding of a UTF-8 Filter expression, at most 16384 decoded bytes. */
        Filter: string;
        /** @description One quoted positive signed 64-bit version of the record. */
        IfMatch: string;
    };
    requestBodies: never;
    headers: never;
    pathItems: never;
}
export type $defs = Record<string, never>;
export interface operations {
    listFunctions: {
        parameters: {
            query?: {
                /** @description Maximum items requested. Values above 200 are capped at 200. */
                limit?: components["parameters"]["Limit"];
                /** @description Encrypted and authenticated continuation bound to this project, principal, path, filter and effective limit. Expires after 15 minutes and on restart. */
                cursor?: components["parameters"]["Cursor"];
            };
            header?: never;
            path: {
                /** @description Opaque project identifier. */
                project_id: components["parameters"]["Project"];
            };
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Function metadata. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["FunctionPage"];
                };
            };
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            503: components["responses"]["Unavailable"];
        };
    };
    createFunction: {
        parameters: {
            query?: never;
            header?: {
                /** @description Required for cookie mutations. */
                Origin?: components["parameters"]["BrowserOrigin"];
                /** @description Required for cookie mutations. */
                "X-Nucleus-CSRF"?: components["parameters"]["BrowserCSRF"];
            };
            path: {
                /** @description Opaque project identifier. */
                project_id: components["parameters"]["Project"];
            };
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["CreateFunction"];
            };
        };
        responses: {
            /** @description Function metadata with initial active revision. */
            201: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["Function"];
                };
            };
            400: components["responses"]["BadRequest"];
            403: components["responses"]["Denied"];
            409: components["responses"]["Conflict"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    listFunctionRevisions: {
        parameters: {
            query?: {
                /** @description Maximum items requested. Values above 200 are capped at 200. */
                limit?: components["parameters"]["Limit"];
            };
            header?: never;
            path: {
                /** @description Opaque project identifier. */
                project_id: components["parameters"]["Project"];
                function_id: string;
            };
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Revision metadata. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["FunctionRevisionPage"];
                };
            };
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            503: components["responses"]["Unavailable"];
        };
    };
    addFunctionRevision: {
        parameters: {
            query?: never;
            header?: {
                /** @description Required for cookie mutations. */
                Origin?: components["parameters"]["BrowserOrigin"];
                /** @description Required for cookie mutations. */
                "X-Nucleus-CSRF"?: components["parameters"]["BrowserCSRF"];
            };
            path: {
                /** @description Opaque project identifier. */
                project_id: components["parameters"]["Project"];
                function_id: string;
            };
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["CreateFunctionRevision"];
            };
        };
        responses: {
            /** @description New immutable revision metadata. */
            201: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["FunctionRevision"];
                };
            };
            400: components["responses"]["BadRequest"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    setActiveFunctionRevision: {
        parameters: {
            query?: never;
            header?: {
                /** @description Required for cookie mutations. */
                Origin?: components["parameters"]["BrowserOrigin"];
                /** @description Required for cookie mutations. */
                "X-Nucleus-CSRF"?: components["parameters"]["BrowserCSRF"];
            };
            path: {
                /** @description Opaque project identifier. */
                project_id: components["parameters"]["Project"];
                function_id: string;
            };
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["SetActiveFunctionRevision"];
            };
        };
        responses: {
            /** @description Updated function metadata. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["Function"];
                };
            };
            400: components["responses"]["BadRequest"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            503: components["responses"]["Unavailable"];
        };
    };
    listSecrets: {
        parameters: {
            query?: {
                /** @description Maximum items requested. Values above 200 are capped at 200. */
                limit?: components["parameters"]["Limit"];
            };
            header?: never;
            path: {
                /** @description Opaque project identifier. */
                project_id: components["parameters"]["Project"];
            };
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Secret metadata page. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["SecretPage"];
                };
            };
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            503: components["responses"]["Unavailable"];
        };
    };
    createSecret: {
        parameters: {
            query?: never;
            header?: {
                /** @description Required for cookie mutations. */
                Origin?: components["parameters"]["BrowserOrigin"];
                /** @description Required for cookie mutations. */
                "X-Nucleus-CSRF"?: components["parameters"]["BrowserCSRF"];
            };
            path: {
                /** @description Opaque project identifier. */
                project_id: components["parameters"]["Project"];
            };
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["CreateSecret"];
            };
        };
        responses: {
            /** @description Secret metadata. The value is omitted. */
            201: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["SecretMetadata"];
                };
            };
            400: components["responses"]["BadRequest"];
            403: components["responses"]["Denied"];
            503: components["responses"]["Unavailable"];
        };
    };
    createSecretVersion: {
        parameters: {
            query?: never;
            header?: {
                /** @description Required for cookie mutations. */
                Origin?: components["parameters"]["BrowserOrigin"];
                /** @description Required for cookie mutations. */
                "X-Nucleus-CSRF"?: components["parameters"]["BrowserCSRF"];
            };
            path: {
                /** @description Opaque project identifier. */
                project_id: components["parameters"]["Project"];
                secret_id: string;
            };
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["SecretValue"];
            };
        };
        responses: {
            /** @description Updated secret metadata. The value is omitted. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["SecretMetadata"];
                };
            };
            400: components["responses"]["BadRequest"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            503: components["responses"]["Unavailable"];
        };
    };
    revokeSecret: {
        parameters: {
            query?: never;
            header?: {
                /** @description Required for cookie mutations. */
                Origin?: components["parameters"]["BrowserOrigin"];
                /** @description Required for cookie mutations. */
                "X-Nucleus-CSRF"?: components["parameters"]["BrowserCSRF"];
            };
            path: {
                /** @description Opaque project identifier. */
                project_id: components["parameters"]["Project"];
                secret_id: string;
            };
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Secret revoked. */
            204: {
                headers: {
                    [name: string]: unknown;
                };
                content?: never;
            };
            400: components["responses"]["BadRequest"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            503: components["responses"]["Unavailable"];
        };
    };
    createRealtimeTicket: {
        parameters: {
            query?: never;
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
                /** @description Required for cookie mutations. */
                Origin?: components["parameters"]["BrowserOrigin"];
                /** @description Required for cookie mutations. */
                "X-Nucleus-CSRF"?: components["parameters"]["BrowserCSRF"];
            };
            path: {
                /** @description Opaque project identifier. */
                project_id: components["parameters"]["Project"];
            };
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Ticket created. Expires within 60 seconds and can be consumed once. */
            201: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["RealtimeTicket"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    getLiveness: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Healthy. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "text/plain": string;
                };
            };
        };
    };
    getReadiness: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Healthy. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "text/plain": string;
                };
            };
            /** @description Unavailable. */
            503: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "text/plain": string;
                };
            };
        };
    };
    getOperatorMetrics: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Prometheus text exposition format 0.0.4. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "text/plain": string;
                };
            };
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["AdminDenied"];
            503: components["responses"]["Unavailable"];
        };
    };
    login: {
        parameters: {
            query?: never;
            header?: never;
            path: {
                /** @description Opaque project identifier. */
                project_id: components["parameters"]["Project"];
            };
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["Login"];
            };
        };
        responses: {
            /** @description Authenticate a verified project user */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["Credentials"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    refresh: {
        parameters: {
            query?: never;
            header?: never;
            path: {
                /** @description Opaque project identifier. */
                project_id: components["parameters"]["Project"];
            };
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["Refresh"];
            };
        };
        responses: {
            /** @description Rotate a project refresh credential */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["Credentials"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            404: components["responses"]["NotFound"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    logout: {
        parameters: {
            query?: never;
            header?: never;
            path: {
                /** @description Opaque project identifier. */
                project_id: components["parameters"]["Project"];
            };
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Revoke the current session */
            204: {
                headers: {
                    [name: string]: unknown;
                };
                content?: never;
            };
            401: components["responses"]["Unauthenticated"];
            404: components["responses"]["NotFound"];
            413: components["responses"]["TooLarge"];
            503: components["responses"]["Unavailable"];
        };
    };
    getMe: {
        parameters: {
            query?: never;
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
            };
            path: {
                /** @description Opaque project identifier. */
                project_id: components["parameters"]["Project"];
            };
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Read the current project identity */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["Identity"];
                };
            };
            401: components["responses"]["Unauthenticated"];
            404: components["responses"]["NotFound"];
            413: components["responses"]["TooLarge"];
            503: components["responses"]["Unavailable"];
        };
    };
    listCollections: {
        parameters: {
            query?: {
                /** @description Maximum items requested. Values above 200 are capped at 200. */
                limit?: components["parameters"]["Limit"];
                /** @description Encrypted and authenticated continuation bound to this project, principal, path, filter and effective limit. Expires after 15 minutes and on restart. */
                cursor?: components["parameters"]["Cursor"];
            };
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
            };
            path: {
                /** @description Opaque project identifier. */
                project_id: components["parameters"]["Project"];
            };
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description List authorized collections */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["CollectionPage"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            413: components["responses"]["TooLarge"];
            503: components["responses"]["Unavailable"];
        };
    };
    createCollection: {
        parameters: {
            query?: never;
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
                /** @description Required for cookie mutations. */
                Origin?: components["parameters"]["BrowserOrigin"];
                /** @description Required for cookie mutations. */
                "X-Nucleus-CSRF"?: components["parameters"]["BrowserCSRF"];
            };
            path: {
                /** @description Opaque project identifier. */
                project_id: components["parameters"]["Project"];
            };
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["CreateCollection"];
            };
        };
        responses: {
            /** @description Create a collection */
            201: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["Collection"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            413: components["responses"]["TooLarge"];
            503: components["responses"]["Unavailable"];
        };
    };
    listRecords: {
        parameters: {
            query?: {
                /** @description Maximum items requested. Values above 200 are capped at 200. */
                limit?: components["parameters"]["Limit"];
                /** @description Encrypted and authenticated continuation bound to this project, principal, path, filter and effective limit. Expires after 15 minutes and on restart. */
                cursor?: components["parameters"]["Cursor"];
                /** @description Unpadded base64url encoding of a UTF-8 Filter expression, at most 16384 decoded bytes. */
                filter?: components["parameters"]["Filter"];
            };
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
            };
            path: {
                /** @description Opaque project identifier. */
                project_id: components["parameters"]["Project"];
                /** @description Opaque collection identifier. */
                id: components["parameters"]["Collection"];
            };
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description List authorized records */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["RecordPage"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            413: components["responses"]["TooLarge"];
            503: components["responses"]["Unavailable"];
        };
    };
    createRecord: {
        parameters: {
            query?: never;
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
                /** @description Required for cookie mutations. */
                Origin?: components["parameters"]["BrowserOrigin"];
                /** @description Required for cookie mutations. */
                "X-Nucleus-CSRF"?: components["parameters"]["BrowserCSRF"];
            };
            path: {
                /** @description Opaque project identifier. */
                project_id: components["parameters"]["Project"];
                /** @description Opaque collection identifier. */
                id: components["parameters"]["Collection"];
            };
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["RecordData"];
            };
        };
        responses: {
            /** @description Create a record */
            201: {
                headers: {
                    /** @description Current quoted record version. */
                    ETag?: string;
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["Record"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            413: components["responses"]["TooLarge"];
            503: components["responses"]["Unavailable"];
        };
    };
    getRecord: {
        parameters: {
            query?: never;
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
            };
            path: {
                /** @description Opaque project identifier. */
                project_id: components["parameters"]["Project"];
                /** @description Opaque collection identifier. */
                id: components["parameters"]["Collection"];
                /** @description Opaque record identifier. */
                record_id: components["parameters"]["Record"];
            };
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Read a record */
            200: {
                headers: {
                    /** @description Current quoted record version. */
                    ETag?: string;
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["Record"];
                };
            };
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            413: components["responses"]["TooLarge"];
            503: components["responses"]["Unavailable"];
        };
    };
    deleteRecord: {
        parameters: {
            query?: never;
            header: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
                /** @description Required for cookie mutations. */
                Origin?: components["parameters"]["BrowserOrigin"];
                /** @description Required for cookie mutations. */
                "X-Nucleus-CSRF"?: components["parameters"]["BrowserCSRF"];
                /** @description One quoted positive signed 64-bit version of the record. */
                "If-Match": components["parameters"]["IfMatch"];
            };
            path: {
                /** @description Opaque project identifier. */
                project_id: components["parameters"]["Project"];
                /** @description Opaque collection identifier. */
                id: components["parameters"]["Collection"];
                /** @description Opaque record identifier. */
                record_id: components["parameters"]["Record"];
            };
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Delete a record */
            204: {
                headers: {
                    [name: string]: unknown;
                };
                content?: never;
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            503: components["responses"]["Unavailable"];
        };
    };
    updateRecord: {
        parameters: {
            query?: never;
            header: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
                /** @description Required for cookie mutations. */
                Origin?: components["parameters"]["BrowserOrigin"];
                /** @description Required for cookie mutations. */
                "X-Nucleus-CSRF"?: components["parameters"]["BrowserCSRF"];
                /** @description One quoted positive signed 64-bit version of the record. */
                "If-Match": components["parameters"]["IfMatch"];
            };
            path: {
                /** @description Opaque project identifier. */
                project_id: components["parameters"]["Project"];
                /** @description Opaque collection identifier. */
                id: components["parameters"]["Collection"];
                /** @description Opaque record identifier. */
                record_id: components["parameters"]["Record"];
            };
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["RecordData"];
            };
        };
        responses: {
            /** @description Update a record */
            200: {
                headers: {
                    /** @description Current quoted record version. */
                    ETag?: string;
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["Record"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            503: components["responses"]["Unavailable"];
        };
    };
    listBuckets: {
        parameters: {
            query?: {
                /** @description Maximum items requested. Values above 200 are capped at 200. */
                limit?: components["parameters"]["Limit"];
                /** @description Encrypted and authenticated continuation bound to this project, principal, path, filter and effective limit. Expires after 15 minutes and on restart. */
                cursor?: components["parameters"]["Cursor"];
            };
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
            };
            path: {
                project_id: string;
            };
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Success. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["BucketPage"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    createBucket: {
        parameters: {
            query?: never;
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
                /** @description Required when using browser cookies. */
                Origin?: string;
                /** @description Required when using browser cookies. */
                "X-Nucleus-CSRF"?: string;
            };
            path: {
                project_id: string;
            };
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["NewBucket"];
            };
        };
        responses: {
            /** @description Success. */
            201: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["Bucket"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    uploadObject: {
        parameters: {
            query?: never;
            header: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
                /** @description Required when using browser cookies. */
                Origin?: string;
                /** @description Required when using browser cookies. */
                "X-Nucleus-CSRF"?: string;
                /** @description Expected total object bytes. */
                "X-Upload-Size": number;
                "X-Content-SHA256"?: string;
                /** @description Display metadata only. Use RFC 8187 UTF-8 extended form (UTF-8'' prefix and percent-encoded UTF-8 bytes). Legacy ASCII values without the prefix are accepted; values with the prefix are decoded as RFC 8187. Never a filesystem path. */
                "X-Object-Key"?: string;
            };
            path: {
                project_id: string;
                bucket_id: string;
            };
            cookie?: never;
        };
        /** @description Stream exactly X-Upload-Size bytes; Content-Type is ignored and stored bytes are served as application/octet-stream. */
        requestBody: {
            content: {
                "application/octet-stream": string;
            };
        };
        responses: {
            /** @description Success. */
            201: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["Object"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    listObjects: {
        parameters: {
            query?: {
                /** @description Maximum items requested. Values above 200 are capped at 200. */
                limit?: components["parameters"]["Limit"];
                /** @description Encrypted and authenticated continuation bound to this project, principal, path, filter and effective limit. Expires after 15 minutes and on restart. */
                cursor?: components["parameters"]["Cursor"];
            };
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
            };
            path: {
                project_id: string;
                bucket_id: string;
            };
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Success. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["ObjectPage"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    downloadObject: {
        parameters: {
            query?: never;
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
            };
            path: {
                project_id: string;
                bucket_id: string;
                object_id: string;
            };
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Private object bytes. */
            200: {
                headers: {
                    "Content-Disposition"?: string;
                    "X-Content-Type-Options"?: "nosniff";
                    [name: string]: unknown;
                };
                content: {
                    "application/octet-stream": string;
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    deleteObject: {
        parameters: {
            query?: never;
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
                /** @description Required when using browser cookies. */
                Origin?: string;
                /** @description Required when using browser cookies. */
                "X-Nucleus-CSRF"?: string;
            };
            path: {
                project_id: string;
                bucket_id: string;
                object_id: string;
            };
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Success. */
            204: {
                headers: {
                    [name: string]: unknown;
                };
                content?: never;
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    createDownloadURL: {
        parameters: {
            query?: never;
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
                /** @description Required when using browser cookies. */
                Origin?: string;
                /** @description Required when using browser cookies. */
                "X-Nucleus-CSRF"?: string;
            };
            path: {
                project_id: string;
                bucket_id: string;
                object_id: string;
            };
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Success. */
            201: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["DownloadURL"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    downloadSignedObject: {
        parameters: {
            query?: never;
            header?: never;
            path: {
                project_id: string;
                token: string;
            };
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Private object bytes. */
            200: {
                headers: {
                    "Content-Disposition"?: string;
                    "X-Content-Type-Options"?: "nosniff";
                    [name: string]: unknown;
                };
                content: {
                    "application/octet-stream": string;
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    listBucketPolicies: {
        parameters: {
            query?: never;
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
            };
            path: {
                project_id: string;
                bucket_id: string;
            };
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Success. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["BucketPolicySet"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    replaceBucketPolicies: {
        parameters: {
            query?: never;
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
                /** @description Required when using browser cookies. */
                Origin?: string;
                /** @description Required when using browser cookies. */
                "X-Nucleus-CSRF"?: string;
            };
            path: {
                project_id: string;
                bucket_id: string;
            };
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["ReplaceBucketPolicies"];
            };
        };
        responses: {
            /** @description Success. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["BucketPolicySet"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["AdminDenied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    operatorLogin: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["Login"];
            };
        };
        responses: {
            /** @description Success. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["OperatorLoginResult"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    operatorRefresh: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["Refresh"];
            };
        };
        responses: {
            /** @description Success. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["Credentials"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    completeOperatorLogin: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["OperatorLoginCompletion"];
            };
        };
        responses: {
            /** @description Success. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["Credentials"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    beginOperatorEnrollment: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["OperatorChallenge"];
            };
        };
        responses: {
            /** @description Success. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["OperatorProvisioning"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    confirmOperatorEnrollment: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["OperatorEnrollmentConfirmation"];
            };
        };
        responses: {
            /** @description Success. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["OperatorEnrollmentResult"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    regenerateOperatorRecoveryCodes: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["OperatorStepUpWithMFA"];
            };
        };
        responses: {
            /** @description Success. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["OperatorRecoveryCodes"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    browserOperatorLogin: {
        parameters: {
            query?: never;
            header: {
                /** @description Required when using browser cookies. */
                Origin: string;
                /** @description Required when using browser cookies. */
                "X-Nucleus-CSRF": string;
            };
            path?: never;
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["Login"];
            };
        };
        responses: {
            /** @description Success. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["BrowserOperatorLoginResult"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    browserBeginOperatorEnrollment: {
        parameters: {
            query?: never;
            header: {
                /** @description Required when using browser cookies. */
                Origin: string;
                /** @description Required when using browser cookies. */
                "X-Nucleus-CSRF": string;
            };
            path?: never;
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["OperatorEmptyRequest"];
            };
        };
        responses: {
            /** @description Success. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["OperatorProvisioning"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    browserCompleteOperatorLogin: {
        parameters: {
            query?: never;
            header: {
                /** @description Required when using browser cookies. */
                Origin: string;
                /** @description Required when using browser cookies. */
                "X-Nucleus-CSRF": string;
            };
            path?: never;
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["OperatorMFACode"];
            };
        };
        responses: {
            /** @description Success. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["BrowserSession"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    browserConfirmOperatorEnrollment: {
        parameters: {
            query?: never;
            header: {
                /** @description Required when using browser cookies. */
                Origin: string;
                /** @description Required when using browser cookies. */
                "X-Nucleus-CSRF": string;
            };
            path?: never;
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["OperatorMFACode"];
            };
        };
        responses: {
            /** @description Success. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["BrowserEnrollmentResult"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    regenerateBrowserOperatorRecoveryCodes: {
        parameters: {
            query?: never;
            header: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
                /** @description Required when using browser cookies. */
                Origin: string;
                /** @description Required when using browser cookies. */
                "X-Nucleus-CSRF": string;
            };
            path?: never;
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["OperatorStepUpWithMFA"];
            };
        };
        responses: {
            /** @description Success. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["OperatorRecoveryCodes"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    operatorGetMe: {
        parameters: {
            query?: never;
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Success. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["OperatorIdentity"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    operatorLogout: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Success. */
            204: {
                headers: {
                    [name: string]: unknown;
                };
                content?: never;
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    operatorStepUp: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["OperatorPasswordProof"];
            };
        };
        responses: {
            /** @description Success. */
            204: {
                headers: {
                    [name: string]: unknown;
                };
                content?: never;
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    userStepUp: {
        parameters: {
            query?: never;
            header?: never;
            path: {
                project_id: string;
            };
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["OperatorPasswordProof"];
            };
        };
        responses: {
            /** @description Success. */
            204: {
                headers: {
                    [name: string]: unknown;
                };
                content?: never;
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    getBrowserCSRF: {
        parameters: {
            query?: never;
            header?: never;
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Success. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["SessionCSRF"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    browserOperatorRefresh: {
        parameters: {
            query?: never;
            header: {
                /** @description Required when using browser cookies. */
                Origin: string;
                /** @description Required when using browser cookies. */
                "X-Nucleus-CSRF": string;
            };
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Success. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["BrowserSession"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    browserOperatorLogout: {
        parameters: {
            query?: never;
            header: {
                /** @description Required when using browser cookies. */
                Origin: string;
                /** @description Required when using browser cookies. */
                "X-Nucleus-CSRF": string;
            };
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Success. */
            204: {
                headers: {
                    [name: string]: unknown;
                };
                content?: never;
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    browserOperatorStepUp: {
        parameters: {
            query?: never;
            header: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
                /** @description Required when using browser cookies. */
                Origin: string;
                /** @description Required when using browser cookies. */
                "X-Nucleus-CSRF": string;
            };
            path?: never;
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["OperatorPasswordProof"];
            };
        };
        responses: {
            /** @description Success. */
            204: {
                headers: {
                    [name: string]: unknown;
                };
                content?: never;
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    browserUserLogin: {
        parameters: {
            query?: never;
            header: {
                /** @description Required when using browser cookies. */
                Origin: string;
                /** @description Required when using browser cookies. */
                "X-Nucleus-CSRF": string;
            };
            path: {
                project_id: string;
            };
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["Login"];
            };
        };
        responses: {
            /** @description Success. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["BrowserSession"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    browserUserRefresh: {
        parameters: {
            query?: never;
            header: {
                /** @description Required when using browser cookies. */
                Origin: string;
                /** @description Required when using browser cookies. */
                "X-Nucleus-CSRF": string;
            };
            path: {
                project_id: string;
            };
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Success. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["BrowserSession"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    browserUserLogout: {
        parameters: {
            query?: never;
            header: {
                /** @description Required when using browser cookies. */
                Origin: string;
                /** @description Required when using browser cookies. */
                "X-Nucleus-CSRF": string;
            };
            path: {
                project_id: string;
            };
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Success. */
            204: {
                headers: {
                    [name: string]: unknown;
                };
                content?: never;
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    browserUserStepUp: {
        parameters: {
            query?: never;
            header: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
                /** @description Required when using browser cookies. */
                Origin: string;
                /** @description Required when using browser cookies. */
                "X-Nucleus-CSRF": string;
            };
            path: {
                project_id: string;
            };
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["PasswordProof"];
            };
        };
        responses: {
            /** @description Success. */
            204: {
                headers: {
                    [name: string]: unknown;
                };
                content?: never;
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    listProjects: {
        parameters: {
            query?: {
                /** @description Maximum items requested. Values above 200 are capped at 200. */
                limit?: components["parameters"]["Limit"];
                /** @description Encrypted and authenticated continuation bound to this project, principal, path, filter and effective limit. Expires after 15 minutes and on restart. */
                cursor?: components["parameters"]["Cursor"];
            };
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Success. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["ProjectPage"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    createProject: {
        parameters: {
            query?: never;
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
                /** @description Required when using browser cookies. */
                Origin?: string;
                /** @description Required when using browser cookies. */
                "X-Nucleus-CSRF"?: string;
            };
            path?: never;
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["NewProject"];
            };
        };
        responses: {
            /** @description Success. */
            201: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["ProjectInfo"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["AdminDenied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    adoptStarter: {
        parameters: {
            query?: never;
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
                /** @description Required when using browser cookies. */
                Origin?: string;
                /** @description Required when using browser cookies. */
                "X-Nucleus-CSRF"?: string;
            };
            path: {
                project_id: string;
            };
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Success. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["ProjectInfo"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["AdminDenied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    listUsers: {
        parameters: {
            query?: {
                /** @description Maximum items requested. Values above 200 are capped at 200. */
                limit?: components["parameters"]["Limit"];
                /** @description Encrypted and authenticated continuation bound to this project, principal, path, filter and effective limit. Expires after 15 minutes and on restart. */
                cursor?: components["parameters"]["Cursor"];
            };
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
            };
            path: {
                project_id: string;
            };
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Success. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["UserPage"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    inviteUser: {
        parameters: {
            query?: never;
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
                /** @description Required when using browser cookies. */
                Origin?: string;
                /** @description Required when using browser cookies. */
                "X-Nucleus-CSRF"?: string;
            };
            path: {
                project_id: string;
            };
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["InviteUser"];
            };
        };
        responses: {
            /** @description Success. */
            201: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["Invitation"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["AdminDenied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    completeInvitation: {
        parameters: {
            query?: never;
            header?: never;
            path: {
                project_id: string;
            };
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["CompleteInvitation"];
            };
        };
        responses: {
            /** @description Success. */
            204: {
                headers: {
                    [name: string]: unknown;
                };
                content?: never;
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    disableUser: {
        parameters: {
            query?: never;
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
                /** @description Required when using browser cookies. */
                Origin?: string;
                /** @description Required when using browser cookies. */
                "X-Nucleus-CSRF"?: string;
            };
            path: {
                project_id: string;
                user_id: string;
            };
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Success. */
            204: {
                headers: {
                    [name: string]: unknown;
                };
                content?: never;
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["AdminDenied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    listMemberships: {
        parameters: {
            query?: {
                /** @description Maximum items requested. Values above 200 are capped at 200. */
                limit?: components["parameters"]["Limit"];
                /** @description Encrypted and authenticated continuation bound to this project, principal, path, filter and effective limit. Expires after 15 minutes and on restart. */
                cursor?: components["parameters"]["Cursor"];
            };
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
            };
            path: {
                project_id: string;
            };
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Success. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["MembershipPage"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    grantRole: {
        parameters: {
            query?: never;
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
                /** @description Required when using browser cookies. */
                Origin?: string;
                /** @description Required when using browser cookies. */
                "X-Nucleus-CSRF"?: string;
            };
            path: {
                project_id: string;
            };
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["RoleChange"];
            };
        };
        responses: {
            /** @description Success. */
            204: {
                headers: {
                    [name: string]: unknown;
                };
                content?: never;
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["AdminDenied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    revokeRole: {
        parameters: {
            query?: never;
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
                /** @description Required when using browser cookies. */
                Origin?: string;
                /** @description Required when using browser cookies. */
                "X-Nucleus-CSRF"?: string;
            };
            path: {
                project_id: string;
            };
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["RoleChange"];
            };
        };
        responses: {
            /** @description Success. */
            204: {
                headers: {
                    [name: string]: unknown;
                };
                content?: never;
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["AdminDenied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    listSessions: {
        parameters: {
            query?: {
                /** @description Maximum items requested. Values above 200 are capped at 200. */
                limit?: components["parameters"]["Limit"];
                /** @description Encrypted and authenticated continuation bound to this project, principal, path, filter and effective limit. Expires after 15 minutes and on restart. */
                cursor?: components["parameters"]["Cursor"];
            };
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
            };
            path: {
                project_id: string;
            };
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Success. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["SessionPage"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    revokeSession: {
        parameters: {
            query?: never;
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
                /** @description Required when using browser cookies. */
                Origin?: string;
                /** @description Required when using browser cookies. */
                "X-Nucleus-CSRF"?: string;
            };
            path: {
                project_id: string;
                session_id: string;
            };
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Success. */
            204: {
                headers: {
                    [name: string]: unknown;
                };
                content?: never;
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["AdminDenied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    listPolicies: {
        parameters: {
            query?: never;
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
            };
            path: {
                project_id: string;
                id: string;
                action: "record.read" | "record.write" | "record.delete";
            };
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Success. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["PolicySet"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    replacePolicy: {
        parameters: {
            query?: never;
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
                /** @description Required when using browser cookies. */
                Origin?: string;
                /** @description Required when using browser cookies. */
                "X-Nucleus-CSRF"?: string;
            };
            path: {
                project_id: string;
                id: string;
                action: "record.read" | "record.write" | "record.delete";
            };
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["ReplacePolicy"];
            };
        };
        responses: {
            /** @description Success. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["PolicySet"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["AdminDenied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    previewPolicy: {
        parameters: {
            query?: never;
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
                /** @description Required when using browser cookies. */
                Origin?: string;
                /** @description Required when using browser cookies. */
                "X-Nucleus-CSRF"?: string;
            };
            path: {
                project_id: string;
                id: string;
                action: "record.read" | "record.write" | "record.delete";
            };
            cookie?: never;
        };
        requestBody: {
            content: {
                "application/json": components["schemas"]["PolicySample"];
            };
        };
        responses: {
            /** @description Success. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["PolicyPreview"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    listProjectAudit: {
        parameters: {
            query?: {
                /** @description Maximum items requested. Values above 200 are capped at 200. */
                limit?: components["parameters"]["Limit"];
                /** @description Encrypted and authenticated continuation bound to this project, principal, path, filter and effective limit. Expires after 15 minutes and on restart. */
                cursor?: components["parameters"]["Cursor"];
            };
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
            };
            path: {
                project_id: string;
            };
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Success. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["AuditPage"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
    listPlatformAudit: {
        parameters: {
            query?: {
                /** @description Maximum items requested. Values above 200 are capped at 200. */
                limit?: components["parameters"]["Limit"];
                /** @description Encrypted and authenticated continuation bound to this project, principal, path, filter and effective limit. Expires after 15 minutes and on restart. */
                cursor?: components["parameters"]["Cursor"];
            };
            header?: {
                /** @description When using browser cookies this optional header restricts the response to that current session. */
                "X-Nucleus-Session"?: components["parameters"]["BrowserSessionID"];
            };
            path?: never;
            cookie?: never;
        };
        requestBody?: never;
        responses: {
            /** @description Success. */
            200: {
                headers: {
                    [name: string]: unknown;
                };
                content: {
                    "application/json": components["schemas"]["AuditPage"];
                };
            };
            400: components["responses"]["BadRequest"];
            401: components["responses"]["Unauthenticated"];
            403: components["responses"]["Denied"];
            404: components["responses"]["NotFound"];
            409: components["responses"]["Conflict"];
            412: components["responses"]["Stale"];
            413: components["responses"]["TooLarge"];
            429: components["responses"]["Limited"];
            503: components["responses"]["Unavailable"];
        };
    };
}
