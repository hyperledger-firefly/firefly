// Copyright © 2025 Kaleido, Inc.
//
// SPDX-License-Identifier: Apache-2.0
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package operations

import (
	"context"
	"database/sql/driver"
	"fmt"
	"sync"

	"github.com/hyperledger-firefly/common/pkg/fftypes"
	"github.com/hyperledger-firefly/common/pkg/i18n"
	"github.com/hyperledger-firefly/common/pkg/log"
	"github.com/hyperledger-firefly/firefly/internal/cache"
	"github.com/hyperledger-firefly/firefly/internal/coreconfig"
	"github.com/hyperledger-firefly/firefly/internal/coremsgs"
	"github.com/hyperledger-firefly/firefly/internal/txcommon"
	"github.com/hyperledger-firefly/firefly/pkg/core"
	"github.com/hyperledger-firefly/firefly/pkg/database"
)

type OperationHandler interface {
	core.Named
	PrepareOperation(ctx context.Context, op *core.Operation) (*core.PreparedOperation, error)
	RunOperation(ctx context.Context, op *core.PreparedOperation) (outputs fftypes.JSONObject, phase core.OpPhase, err error)
	OnOperationUpdate(ctx context.Context, op *core.Operation, update *core.OperationUpdate) error
}

type Manager interface {
	RegisterHandler(ctx context.Context, handler OperationHandler, ops []core.OpType)
	PrepareOperation(ctx context.Context, op *core.Operation) (*core.PreparedOperation, error)
	RunOperation(ctx context.Context, op *core.PreparedOperation, idempotentSubmit bool) (fftypes.JSONObject, error)
	RetryOperation(ctx context.Context, opID *fftypes.UUID) (*core.Operation, error)
	ResubmitOperations(ctx context.Context, txID *fftypes.UUID) (total int, resubmit []*core.Operation, err error)
	AddOrReuseOperation(ctx context.Context, op *core.Operation, hooks ...database.PostCompletionHook) error
	BulkInsertOperations(ctx context.Context, ops ...*core.Operation) error
	SubmitBulkOperationUpdates(ctx context.Context, updates []*core.OperationUpdate) error
	SubmitOperationUpdate(update *core.OperationUpdateAsync)
	GetOperationByIDCached(ctx context.Context, opID *fftypes.UUID) (*core.Operation, error)
	ResolveOperationByID(ctx context.Context, opID *fftypes.UUID, op *core.OperationUpdateDTO) error
	Start() error
	WaitStop()
}

// ConflictError can be implemented by connectors to report that they already hold a submission with
// this operation ID. The operation is then treated as submitted, rather than failed.
type ConflictError interface {
	IsConflictError() bool
}

func IsConflictError(err error) bool {
	conflictErr, ok := err.(ConflictError)
	return ok && conflictErr.IsConflictError()
}

func ErrTernary(err error, ifErr, ifNoError core.OpPhase) core.OpPhase {
	phase := ifErr
	if err == nil {
		phase = ifNoError
	}
	return phase
}

type operationsManager struct {
	ctx       context.Context
	namespace string
	database  database.Plugin
	handlers  map[core.OpType]OperationHandler
	txHelper  txcommon.Helper
	updater   *operationUpdater
	cache     cache.CInterface
	// inflight holds the operations with an idempotent submission currently running on this node,
	// so a resubmit does not race the original submit to the connector
	inflightLock sync.Mutex
	inflight     map[fftypes.UUID]struct{}
}

// SubmitBulkOperationUpdates implements Manager.
func (om *operationsManager) SubmitBulkOperationUpdates(ctx context.Context, updates []*core.OperationUpdate) error {
	for _, update := range updates {
		errString := ""
		if update.ErrorMessage != "" {
			errString = fmt.Sprintf(" error=%s", update.ErrorMessage)
		}
		log.L(om.ctx).Debugf("%s updating operation %s status=%s%s", update.Plugin, update.NamespacedOpID, update.Status, errString)
	}
	return om.updater.SubmitBulkOperationUpdates(ctx, updates)
}

func NewOperationsManager(ctx context.Context, ns string, di database.Plugin, txHelper txcommon.Helper, cacheManager cache.Manager) (Manager, error) {
	if di == nil || txHelper == nil {
		return nil, i18n.NewError(ctx, coremsgs.MsgInitializationNilDepError, "OperationsManager")
	}

	cache, err := cacheManager.GetCache(
		cache.NewCacheConfig(
			ctx,
			coreconfig.CacheOperationsLimit,
			coreconfig.CacheOperationsTTL,
			ns,
		),
	)

	if err != nil {
		return nil, err
	}

	om := &operationsManager{
		ctx:       ctx,
		namespace: ns,
		database:  di,
		txHelper:  txHelper,
		handlers:  make(map[core.OpType]OperationHandler),
		inflight:  make(map[fftypes.UUID]struct{}),
	}
	om.updater = newOperationUpdater(ctx, om, di, txHelper)
	om.cache = cache
	return om, nil
}

func (om *operationsManager) RegisterHandler(ctx context.Context, handler OperationHandler, ops []core.OpType) {
	for _, opType := range ops {
		log.L(ctx).Debugf("OpType=%s registered to handler %s", opType, handler.Name())
		om.handlers[opType] = handler
	}
}

func (om *operationsManager) PrepareOperation(ctx context.Context, op *core.Operation) (*core.PreparedOperation, error) {
	handler, ok := om.handlers[op.Type]
	if !ok {
		return nil, i18n.NewError(ctx, coremsgs.MsgOperationNotSupported, op.Type)
	}
	return handler.PrepareOperation(ctx, op)
}

func (om *operationsManager) ResubmitOperations(ctx context.Context, txID *fftypes.UUID) (int, []*core.Operation, error) {
	var resubmitErr error
	fb := database.OperationQueryFactory.NewFilter(ctx)
	filter := fb.And(
		fb.Eq("tx", txID),
	)
	allOperations, _, opErr := om.database.GetOperations(ctx, om.namespace, filter)

	if opErr != nil {
		// Couldn't query operations. Log and return the original error
		log.L(ctx).Errorf("Failed to lookup initialized operations for TX %v: %v", txID, opErr)
		return -1, nil, opErr
	}

	initializedOperations := make([]*core.Operation, 0, len(allOperations))
	for _, op := range allOperations {
		if op.Status == core.OpStatusInitialized {
			initializedOperations = append(initializedOperations, op)
		}
	}

	resubmitted := []*core.Operation{}
	for _, nextInitializedOp := range initializedOperations {
		// Check the cache to cover the window while we're flushing an update to storage in the workers
		cachedOp := om.getCachedOperation(nextInitializedOp.ID)
		if cachedOp != nil && cachedOp.Status != core.OpStatusInitialized {
			log.L(ctx).Debugf("Skipping re-submission of operation %s with un-flushed storage update in cache. Cached status=%s", nextInitializedOp.ID, cachedOp.Status)
			continue
		}
		var didResubmit bool
		didResubmit, resubmitErr = om.resubmitOperation(ctx, txID, nextInitializedOp)
		if resubmitErr != nil {
			break
		}
		if didResubmit {
			log.L(ctx).Infof("Operation %s resubmitted as part of idempotent retry of TX %s", nextInitializedOp.ID, txID)
			resubmitted = append(resubmitted, nextInitializedOp)
		}
	}
	return len(allOperations), resubmitted, resubmitErr
}

// resubmitOperation submits an initialized operation again, unless another submission of it is in flight on
// this node, or the connector already holds it. It returns true only if this call submitted the operation.
func (om *operationsManager) resubmitOperation(ctx context.Context, txID *fftypes.UUID, op *core.Operation) (bool, error) {
	if !om.claimSubmission(op.ID) {
		log.L(ctx).Infof("Skipping re-submission of operation %s for TX %s, as a submission is already in flight", op.ID, txID)
		return false, nil
	}
	defer om.releaseSubmission(op.ID)
	prepOp, _ := om.PrepareOperation(ctx, op)
	_, err := om.runOperation(ctx, prepOp, true /* we only call ResubmitOperations in idempotent submit cases */)
	if IsConflictError(err) {
		// The connector already holds this operation, so an earlier request submitted it before its
		// status update was flushed. This request has not resubmitted anything.
		log.L(ctx).Infof("Operation %s already submitted to connector for TX %s", op.ID, txID)
		return false, nil
	}
	return err == nil, err
}

// claimSubmission records that a submission of the operation is in flight on this node. It returns false,
// and records nothing, if another submission already holds the claim. Only a caller that got true may
// release the claim, so a submission never clears a claim held by another.
func (om *operationsManager) claimSubmission(id *fftypes.UUID) bool {
	om.inflightLock.Lock()
	defer om.inflightLock.Unlock()
	if _, held := om.inflight[*id]; held {
		return false
	}
	om.inflight[*id] = struct{}{}
	return true
}

func (om *operationsManager) releaseSubmission(id *fftypes.UUID) {
	om.inflightLock.Lock()
	defer om.inflightLock.Unlock()
	delete(om.inflight, *id)
}

func (om *operationsManager) RunOperation(ctx context.Context, op *core.PreparedOperation, idempotentSubmit bool) (fftypes.JSONObject, error) {
	if idempotentSubmit && op.ID != nil {
		// Mark the submission as in flight, so a request that reuses the idempotency key while we are
		// talking to the connector is told the transaction exists, rather than submitting it again.
		// If another request already holds the claim, that request owns the submission and reports its
		// outcome, both to its own caller and on the operation, so we do not submit or update the operation.
		if !om.claimSubmission(op.ID) {
			log.L(ctx).Infof("Operation %s %s is already being submitted by another request", op.Type, op.ID)
			return nil, i18n.NewError(ctx, coremsgs.MsgOperationSubmissionInFlight, op.ID)
		}
		defer om.releaseSubmission(op.ID)
	}
	outputs, err := om.runOperation(ctx, op, idempotentSubmit)
	if IsConflictError(err) {
		// The connector already holds this submission, for example after a retried request, so it succeeded
		return outputs, nil
	}
	return outputs, err
}

// runOperation returns any conflict error from the handler, after recording the operation as submitted,
// so ResubmitOperations can tell whether it was this call that submitted the operation
func (om *operationsManager) runOperation(ctx context.Context, op *core.PreparedOperation, idempotentSubmit bool) (fftypes.JSONObject, error) {
	handler, ok := om.handlers[op.Type]
	if !ok {
		return nil, i18n.NewError(ctx, coremsgs.MsgOperationNotSupported, op.Type)
	}
	log.L(ctx).Infof("Executing %s operation %s via handler %s", op.Type, op.ID, handler.Name())
	log.L(ctx).Tracef("Operation detail: %+v", op)
	outputs, phase, err := handler.RunOperation(ctx, op)
	switch {
	case err == nil:
		// No error so move us from "Initialized" to "Pending"
		newState := core.OpStatusPending

		if phase == core.OpPhaseComplete {
			// If the operation is actually completed synchronously skip "Pending" state and go to "Succeeded"
			newState = core.OpStatusSucceeded
		}
		om.submitAcceptedOperationUpdate(op, newState, outputs)
	case IsConflictError(err):
		// We are now pending - we know the connector has the action we're attempting to submit.
		// This is not a failure, so no error is recorded on the operation.
		//
		// The async processing in SubmitOperationUpdate does not allow us to go back to pending, if
		// we have progressed to failed through an async event that gets ordered before this update.
		// So this is safe
		log.L(ctx).Infof("Setting operation %s operation %s status to %s after conflict", op.Type, op.ID, core.OpStatusPending)
		om.submitAcceptedOperationUpdate(op, core.OpStatusPending, outputs)
	default:
		var failState core.OpStatus
		switch {
		case phase == core.OpPhaseInitializing && idempotentSubmit:
			// We haven't submitted the operation yet - so we will reuse the operation if the user retires with the same idempotency key
			failState = core.OpStatusInitialized
		case phase == core.OpPhasePending:
			// This error is past the point we have submitted to the connector - idempotency error from here on in on resubmit.
			// This also implies we are continuing to progress the transaction, and expecting it to update through events.
			failState = core.OpStatusPending
		default:
			// Ok, we're failed
			failState = core.OpStatusFailed
		}
		om.SubmitOperationUpdate(&core.OperationUpdateAsync{
			OperationUpdate: core.OperationUpdate{
				NamespacedOpID: op.NamespacedIDString(),
				Plugin:         op.Plugin,
				Status:         failState,
				ErrorMessage:   err.Error(),
				Output:         outputs,
			},
		})
	}
	return outputs, err
}

// submitAcceptedOperationUpdate records that the connector holds the operation. The cache is updated
// straight away, so a resubmit can see the operation has left "Initialized" while the update is being
// flushed to storage by the workers.
func (om *operationsManager) submitAcceptedOperationUpdate(op *core.PreparedOperation, status core.OpStatus, outputs fftypes.JSONObject) {
	om.updateCachedInitializedOperation(op.ID, status)
	om.SubmitOperationUpdate(&core.OperationUpdateAsync{
		OperationUpdate: core.OperationUpdate{
			NamespacedOpID: op.NamespacedIDString(),
			Plugin:         op.Plugin,
			Status:         status,
			Output:         outputs,
		},
	})
}

func (om *operationsManager) findLatestRetry(ctx context.Context, opID *fftypes.UUID) (op *core.Operation, err error) {
	op, err = om.GetOperationByIDCached(ctx, opID)
	if err != nil {
		return nil, err
	}
	if op.Retry == nil {
		return op, nil
	}
	return om.findLatestRetry(ctx, op.Retry)
}

func (om *operationsManager) RetryOperation(ctx context.Context, opID *fftypes.UUID) (op *core.Operation, err error) {
	var po *core.PreparedOperation
	var idempotencyKey core.IdempotencyKey
	err = om.database.RunAsGroup(ctx, func(ctx context.Context) error {
		parent, err := om.findLatestRetry(ctx, opID)
		if err != nil {
			return err
		}
		// Deep copy the operation so the parent ID will not get overwritten
		op = parent.DeepCopy()

		tx, err := om.updater.txHelper.GetTransactionByIDCached(ctx, op.Transaction)
		if err != nil {
			return err
		}
		if tx != nil {
			idempotencyKey = tx.IdempotencyKey
		}

		// Create a copy of the operation with a new ID
		op.ID = fftypes.NewUUID()
		op.Status = core.OpStatusInitialized
		op.Error = ""
		op.Output = nil
		op.Created = fftypes.Now()
		op.Updated = op.Created
		if err = om.database.InsertOperation(ctx, op); err != nil {
			return err
		}
		om.cacheOperation(op)

		// Update the old operation to point to the new one
		update := database.OperationQueryFactory.NewUpdate(ctx).Set("retry", op.ID)
		om.updateCachedOperation(opID, "", nil, nil, op.ID)
		if _, err := om.database.UpdateOperation(ctx, om.namespace, opID, nil, update); err != nil {
			return err
		}

		po, err = om.PrepareOperation(ctx, op)
		return err
	})
	if err != nil {
		return nil, err
	}

	log.L(ctx).Debugf("Retry initiation for operation %s idempotencyKey=%s", po.NamespacedIDString(), idempotencyKey)
	_, err = om.RunOperation(ctx, po, idempotencyKey != "")
	return op, err
}

func (om *operationsManager) ResolveOperationByID(ctx context.Context, opID *fftypes.UUID, op *core.OperationUpdateDTO) error {
	return om.updater.resolveOperation(ctx, om.namespace, opID, op.Status, op.Error, op.Output)
}

func (om *operationsManager) SubmitOperationUpdate(update *core.OperationUpdateAsync) {
	errString := ""
	if update.ErrorMessage != "" {
		errString = fmt.Sprintf(" error=%s", update.ErrorMessage)
	}
	log.L(om.ctx).Debugf("%s updating operation %s status=%s%s", update.Plugin, update.NamespacedOpID, update.Status, errString)
	om.updater.SubmitOperationUpdate(om.ctx, update)
}

func (om *operationsManager) Start() error {
	om.updater.start()
	return nil
}

func (om *operationsManager) WaitStop() {
	om.updater.close()
}

func (om *operationsManager) GetOperationByIDCached(ctx context.Context, opID *fftypes.UUID) (*core.Operation, error) {
	if cached := om.getCachedOperation(opID); cached != nil {
		return cached, nil
	}
	op, err := om.database.GetOperationByID(ctx, om.namespace, opID)
	if err == nil && op != nil {
		om.cacheOperation(op)
	}
	return op, err
}

func (om *operationsManager) getOperationsCached(ctx context.Context, opIDs []*fftypes.UUID) ([]*core.Operation, error) {
	ops := make([]*core.Operation, 0, len(opIDs))
	cacheMisses := make([]driver.Value, 0)
	for _, id := range opIDs {
		if op := om.getCachedOperation(id); op != nil {
			ops = append(ops, op)
		} else {
			cacheMisses = append(cacheMisses, id)
		}
	}

	if len(cacheMisses) > 0 {
		opFilter := database.OperationQueryFactory.NewFilter(ctx).In("id", cacheMisses)
		dbOps, _, err := om.database.GetOperations(ctx, om.namespace, opFilter)
		if err != nil {
			return nil, err
		}
		for _, op := range dbOps {
			om.cacheOperation(op)
		}
		ops = append(ops, dbOps...)
	}
	return ops, nil
}

func (om *operationsManager) getCachedOperation(id *fftypes.UUID) *core.Operation {
	if cachedValue := om.cache.Get(id.String()); cachedValue != nil {
		return cachedValue.(*core.Operation)
	}
	return nil
}

func (om *operationsManager) cacheOperation(op *core.Operation) {
	om.cache.Set(op.ID.String(), op)
}

// updateCachedInitializedOperation moves a cached operation out of "Initialized". It never changes an
// operation that has already progressed, as later updates can be applied before this one.
func (om *operationsManager) updateCachedInitializedOperation(id *fftypes.UUID, status core.OpStatus) {
	if id == nil {
		return
	}
	if cached := om.getCachedOperation(id); cached != nil && cached.Status == core.OpStatusInitialized {
		cached.Status = status
	}
}

func (om *operationsManager) updateCachedOperation(id *fftypes.UUID, status core.OpStatus, errorMsg *string, output fftypes.JSONObject, retry *fftypes.UUID) {
	if cachedValue := om.cache.Get(id.String()); cachedValue != nil {
		val := cachedValue.(*core.Operation)
		if status != "" {
			val.Status = status
		}
		if errorMsg != nil {
			val.Error = *errorMsg
		}
		if output != nil {
			val.Output = output
		}
		if retry != nil {
			val.Retry = retry
		}
		om.cacheOperation(val)
	}
}
