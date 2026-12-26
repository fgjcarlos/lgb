// subscription.go — what the gate adds to gopcua's subscription services.
package opcua

import (
	opcserver "github.com/gopcua/opcua/server"
	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uasc"
)

const minPublishingInterval = 50.0 // ms

// createSubscription raises the publishing interval to the gateway's floor;
// gopcua's own is 1 ms, a ticker per subscription at 1 kHz.
func (g *gate) createSubscription(sc *uasc.SecureChannel, r ua.Request, reqID uint32) (ua.Response, error) {
	req, ok := r.(*ua.CreateSubscriptionRequest)
	if !ok {
		return nil, ua.StatusBadRequestTypeInvalid
	}
	if !(req.RequestedPublishingInterval >= minPublishingInterval) { // NaN included
		req.RequestedPublishingInterval = minPublishingInterval
	}
	return g.srv.SubscriptionService.CreateSubscription(sc, r, reqID)
}

// createMonitoredItems replaces gopcua's, which locks the items and then the
// subscriptions while DeleteSubscription does the opposite: both at once stop
// the whole server for good. It also reads each node once for the initial
// values, not once per item times the items of the node.
func (g *gate) createMonitoredItems(_ *uasc.SecureChannel, r ua.Request, _ uint32) (ua.Response, error) {
	req, ok := r.(*ua.CreateMonitoredItemsRequest)
	if !ok {
		return nil, ua.StatusBadRequestTypeInvalid
	}
	if len(req.ItemsToCreate) == 0 {
		return nil, ua.StatusBadNothingToDo
	}
	for _, item := range req.ItemsToCreate {
		if item == nil || item.ItemToMonitor == nil || item.ItemToMonitor.NodeID == nil || item.RequestedParameters == nil {
			return nil, ua.StatusBadDecodingError
		}
	}

	subscriptions, items := g.srv.SubscriptionService, g.srv.MonitoredItemService
	subscriptions.Mu.Lock()
	defer subscriptions.Mu.Unlock()
	sub := subscriptions.Subs[req.SubscriptionID]
	if sub == nil || sub.Session.AuthTokenID.String() != req.RequestHeader.AuthenticationToken.String() {
		return nil, ua.StatusBadSubscriptionIDInvalid
	}
	items.Mu.Lock()
	defer items.Mu.Unlock()

	results := make([]*ua.MonitoredItemCreateResult, len(req.ItemsToCreate))
	nodes := make(map[string]*ua.NodeID)
	for i, itemReq := range req.ItemsToCreate {
		item := &opcserver.MonitoredItem{ID: items.NextID(), Sub: sub, Req: itemReq}
		node := itemReq.ItemToMonitor.NodeID.String()
		items.Items[item.ID] = item
		items.Nodes[node] = append(items.Nodes[node], item)
		items.Subs[sub.ID] = append(items.Subs[sub.ID], item)
		nodes[node] = itemReq.ItemToMonitor.NodeID
		results[i] = &ua.MonitoredItemCreateResult{
			StatusCode:              ua.StatusOK,
			MonitoredItemID:         item.ID,
			RevisedSamplingInterval: sub.RevisedPublishingInterval,
			RevisedQueueSize:        1,
			FilterResult:            ua.NewExtensionObject(nil),
		}
	}
	go func() { // the initial values; it waits for the locks held here
		for _, node := range nodes {
			items.ChangeNotification(node)
		}
	}()

	return &ua.CreateMonitoredItemsResponse{
		ResponseHeader:  responseHeader(req.RequestHeader.RequestHandle, ua.StatusOK),
		Results:         results,
		DiagnosticInfos: []*ua.DiagnosticInfo{},
	}, nil
}

// dropSubscriptions removes the subscriptions of the session gopcua knows by
// token: its CloseSession leaves them running.
func (g *gate) dropSubscriptions(token *ua.NodeID) {
	service := g.srv.SubscriptionService
	if service == nil {
		return
	}
	var mine []uint32
	service.Mu.Lock()
	for subID, sub := range service.Subs {
		if sub.Session.AuthTokenID.String() == token.String() {
			mine = append(mine, subID)
		}
	}
	service.Mu.Unlock()
	for _, subID := range mine {
		service.DeleteSubscription(subID)
	}
}
