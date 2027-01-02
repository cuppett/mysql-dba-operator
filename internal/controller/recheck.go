/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Nothing in the cluster changes when something is changed on a server by hand,
// or when a server goes away, so every resource is checked again from time to
// time, and a failure is never left much longer than that.

package controller

import (
	"math/rand/v2"
	"time"

	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	// recheckInterval is about how long a resource is left before it is checked
	// again, and the longest wait before a failed pass is retried.
	recheckInterval = 10 * time.Minute
	// recheckSpread is how much of the interval the wait varies by either way,
	// so that resources listed or created together do not all reach a server at
	// the same moment.
	recheckSpread = 0.1
	// retryFirst is the wait after a first failure, doubling from there, as
	// controller-runtime has it.
	retryFirst = 5 * time.Millisecond
)

// recheck adds to the result of a pass over the object the request for another,
// after about interval, or recheckInterval when that is zero. A failed pass is
// retried instead, and an object being deleted is not checked again — unless
// renewed is set, meaning the pass renewed the object's leases: then the
// requeue is capped at interval (no spread, so the lease cap holds
// exactly) instead of the exponential backoff, which could let a short
// lease lapse while the object keeps failing. The error still returns, so
// backoff bookkeeping and error metrics still see it.
func recheck(result ctrl.Result, err error, object client.Object, interval time.Duration, renewed bool) ctrl.Result {
	if object.GetDeletionTimestamp() != nil {
		return result
	}
	if interval == 0 {
		interval = recheckInterval
	}
	if err != nil && !renewed {
		return result
	}
	if err != nil {
		result.RequeueAfter = interval
		return result
	}
	result.RequeueAfter = time.Duration(float64(interval) * (1 + recheckSpread*(2*rand.Float64()-1)))
	return result
}

// retryLimiter is what controller-runtime uses by default with its priority
// queue, an exponential backoff for each object, up to the longest wait given.
func retryLimiter(longest time.Duration) workqueue.TypedRateLimiter[reconcile.Request] {
	return workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](retryFirst, longest)
}

// controllerOptions are a controller's options. A nil limiter means retries no
// further apart than recheckInterval.
func controllerOptions(limiter workqueue.TypedRateLimiter[reconcile.Request]) controller.Options {
	if limiter == nil {
		limiter = retryLimiter(recheckInterval)
	}
	return controller.Options{RateLimiter: limiter}
}
