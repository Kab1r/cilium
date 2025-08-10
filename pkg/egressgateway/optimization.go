// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package egressgateway

import (
	"context"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
	v1 "k8s.io/api/core/v1"

	k8sLabels "github.com/cilium/cilium/pkg/k8s/slim/k8s/apis/labels"
	// "github.com/cilium/cilium/pkg/lock" // Unused in simplified version
)

// PodGatewayOptimizer provides performance optimizations for pod gateway operations
type PodGatewayOptimizer struct {
	logger logrus.FieldLogger
	
	// Caching
	podCache         *PodCache
	policyCache      *PolicyCache
	interfaceCache   *InterfaceCache
	
	// Rate limiting
	rateLimiter      *RateLimiter
	
	// Connection pooling
	connectionPool   *ConnectionPool
	
	// Batch processing
	batchProcessor   *BatchProcessor
}

// PodCache provides optimized caching for pod information
type PodCache struct {
	mu       sync.RWMutex
	pods     map[string]*CachedPodInfo
	maxSize  int
	ttl      time.Duration
	
	// LRU eviction
	accessOrder []string
}

// CachedPodInfo represents cached pod information
type CachedPodInfo struct {
	Pod           *v1.Pod
	LastAccessed  time.Time
	LastUpdated   time.Time
	NetworkInfo   *NetInterface
	HealthStatus  HealthStatus
	
	// Derived information to avoid recomputation
	LabelHash     uint64
	EndpointID    uint32
	IsVPNPod      bool
}

// PolicyCache provides optimized caching for policy matching
type PolicyCache struct {
	mu           sync.RWMutex
	matchCache   map[string]map[string]bool // policy -> pod -> matches
	selectorHash map[string]uint64          // policy -> selector hash
	maxSize      int
	ttl          time.Duration
}

// InterfaceCache caches network interface discovery results
type InterfaceCache struct {
	mu          sync.RWMutex
	interfaces  map[string]*CachedInterfaceInfo
	maxSize     int
	ttl         time.Duration
}

// CachedInterfaceInfo represents cached interface information
type CachedInterfaceInfo struct {
	Interfaces   map[string]*NetInterface
	VPNInterface *NetInterface
	LastScanned  time.Time
	ScanDuration time.Duration
}

// RateLimiter implements token bucket rate limiting
type RateLimiter struct {
	mu           sync.Mutex
	tokens       int
	maxTokens    int
	refillRate   int
	lastRefill   time.Time
	
	// Per-operation limits
	operationLimits map[string]*OperationLimit
}

// OperationLimit represents rate limiting for specific operations
type OperationLimit struct {
	tokens     int
	maxTokens  int
	refillRate int
	lastRefill time.Time
}

// ConnectionPool manages reusable connections for health checks
type ConnectionPool struct {
	mu          sync.RWMutex
	connections map[string]*PooledConnection
	maxIdle     int
	maxActive   int
	idleTimeout time.Duration
}

// PooledConnection represents a pooled network connection
type PooledConnection struct {
	Target      string
	Connection  interface{} // actual connection type depends on use case
	LastUsed    time.Time
	InUse       bool
	UseCount    int
}

// BatchProcessor processes multiple operations in batches for efficiency
type BatchProcessor struct {
	mu             sync.Mutex
	podUpdates     []*PodUpdateBatch
	policyUpdates  []*PolicyUpdateBatch
	bpfUpdates     []*BPFUpdateBatch
	
	maxBatchSize   int
	flushInterval  time.Duration
	lastFlush      time.Time
	flushChan      chan struct{}
}

// Batch update structures
type PodUpdateBatch struct {
	Operation string // "add", "update", "delete"
	Pod       *v1.Pod
	OldPod    *v1.Pod // for updates
	Timestamp time.Time
}

type PolicyUpdateBatch struct {
	Operation  string
	PolicyName string
	Config     *policyGatewayConfig
	Timestamp  time.Time
}

type BPFUpdateBatch struct {
	MapName   string
	Operation string
	Key       interface{}
	Value     interface{}
	Timestamp time.Time
}

// NewPodGatewayOptimizer creates a new performance optimizer
func NewPodGatewayOptimizer(logger logrus.FieldLogger) *PodGatewayOptimizer {
	optimizer := &PodGatewayOptimizer{
		logger: logger.WithField("component", "pod-gateway-optimizer"),
		podCache: &PodCache{
			pods:        make(map[string]*CachedPodInfo),
			maxSize:     10000,
			ttl:         5 * time.Minute,
			accessOrder: make([]string, 0),
		},
		policyCache: &PolicyCache{
			matchCache:   make(map[string]map[string]bool),
			selectorHash: make(map[string]uint64),
			maxSize:      1000,
			ttl:          10 * time.Minute,
		},
		interfaceCache: &InterfaceCache{
			interfaces: make(map[string]*CachedInterfaceInfo),
			maxSize:    5000,
			ttl:        2 * time.Minute,
		},
		rateLimiter: &RateLimiter{
			tokens:          1000,
			maxTokens:       1000,
			refillRate:      100, // tokens per second
			lastRefill:      time.Now(),
			operationLimits: make(map[string]*OperationLimit),
		},
		connectionPool: &ConnectionPool{
			connections: make(map[string]*PooledConnection),
			maxIdle:     50,
			maxActive:   200,
			idleTimeout: 5 * time.Minute,
		},
		batchProcessor: &BatchProcessor{
			podUpdates:     make([]*PodUpdateBatch, 0),
			policyUpdates:  make([]*PolicyUpdateBatch, 0),
			bpfUpdates:     make([]*BPFUpdateBatch, 0),
			maxBatchSize:   100,
			flushInterval:  1 * time.Second,
			flushChan:      make(chan struct{}, 1),
		},
	}
	
	// Initialize operation-specific rate limits
	optimizer.initializeRateLimits()
	
	return optimizer
}

// Start starts the optimizer background processes
func (o *PodGatewayOptimizer) Start(ctx context.Context) error {
	o.logger.Info("Starting pod gateway optimizer")
	
	// Start cache cleanup routines
	go o.cacheCleanupRoutine(ctx)
	
	// Start rate limiter refill routine
	go o.rateLimiterRefillRoutine(ctx)
	
	// Start batch processor
	go o.batchProcessorRoutine(ctx)
	
	// Start connection pool cleanup
	go o.connectionPoolCleanupRoutine(ctx)
	
	return nil
}

// Stop stops the optimizer
func (o *PodGatewayOptimizer) Stop() {
	o.logger.Info("Stopping pod gateway optimizer")
	// Background routines will stop when context is cancelled
}

// Pod cache operations

// GetCachedPod retrieves a pod from cache
func (o *PodGatewayOptimizer) GetCachedPod(podKey string) (*CachedPodInfo, bool) {
	o.podCache.mu.RLock()
	defer o.podCache.mu.RUnlock()
	
	cachedPod, exists := o.podCache.pods[podKey]
	if !exists || o.isExpired(cachedPod.LastUpdated, o.podCache.ttl) {
		return nil, false
	}
	
	// Update access time
	cachedPod.LastAccessed = time.Now()
	
	return cachedPod, true
}

// CachePod stores a pod in cache
func (o *PodGatewayOptimizer) CachePod(podKey string, pod *v1.Pod, networkInfo *NetInterface) {
	o.podCache.mu.Lock()
	defer o.podCache.mu.Unlock()
	
	cachedInfo := &CachedPodInfo{
		Pod:          pod,
		LastAccessed: time.Now(),
		LastUpdated:  time.Now(),
		NetworkInfo:  networkInfo,
		LabelHash:    o.hashLabels(pod.Labels),
		IsVPNPod:     o.isVPNPod(pod),
	}
	
	// Evict if cache is full
	if len(o.podCache.pods) >= o.podCache.maxSize {
		o.evictLRUPod()
	}
	
	o.podCache.pods[podKey] = cachedInfo
	o.updateAccessOrder(podKey)
}

// Policy cache operations

// CheckPolicyMatch checks if a pod matches a policy, using cache
func (o *PodGatewayOptimizer) CheckPolicyMatch(policyName, podKey string, pod *v1.Pod, policy *policyGatewayConfig) bool {
	o.policyCache.mu.RLock()
	
	// Check if we have a cached result
	if policyMap, exists := o.policyCache.matchCache[policyName]; exists {
		if result, cached := policyMap[podKey]; cached {
			o.policyCache.mu.RUnlock()
			return result
		}
	}
	o.policyCache.mu.RUnlock()
	
	// Compute match result
	result := o.computePolicyMatch(pod, policy)
	
	// Cache the result
	o.cachePolicyMatch(policyName, podKey, result)
	
	return result
}

// Interface cache operations

// GetCachedInterfaces retrieves cached interface information
func (o *PodGatewayOptimizer) GetCachedInterfaces(podKey string) (*CachedInterfaceInfo, bool) {
	o.interfaceCache.mu.RLock()
	defer o.interfaceCache.mu.RUnlock()
	
	cached, exists := o.interfaceCache.interfaces[podKey]
	if !exists || o.isExpired(cached.LastScanned, o.interfaceCache.ttl) {
		return nil, false
	}
	
	return cached, true
}

// CacheInterfaces stores interface information in cache
func (o *PodGatewayOptimizer) CacheInterfaces(podKey string, interfaces map[string]*NetInterface, 
                                            vpnInterface *NetInterface, scanDuration time.Duration) {
	o.interfaceCache.mu.Lock()
	defer o.interfaceCache.mu.Unlock()
	
	// Evict if cache is full
	if len(o.interfaceCache.interfaces) >= o.interfaceCache.maxSize {
		o.evictOldestInterface()
	}
	
	o.interfaceCache.interfaces[podKey] = &CachedInterfaceInfo{
		Interfaces:   interfaces,
		VPNInterface: vpnInterface,
		LastScanned:  time.Now(),
		ScanDuration: scanDuration,
	}
}

// Rate limiting operations

// AllowOperation checks if an operation is allowed by rate limiting
func (o *PodGatewayOptimizer) AllowOperation(operation string) bool {
	o.rateLimiter.mu.Lock()
	defer o.rateLimiter.mu.Unlock()
	
	// Refill tokens
	o.refillTokens()
	
	// Check operation-specific limit first
	if limit, exists := o.rateLimiter.operationLimits[operation]; exists {
		if limit.tokens <= 0 {
			return false
		}
		limit.tokens--
	}
	
	// Check global limit
	if o.rateLimiter.tokens <= 0 {
		return false
	}
	
	o.rateLimiter.tokens--
	return true
}

// Batch processing operations

// BatchPodUpdate adds a pod update to the batch
func (o *PodGatewayOptimizer) BatchPodUpdate(operation string, pod, oldPod *v1.Pod) {
	o.batchProcessor.mu.Lock()
	defer o.batchProcessor.mu.Unlock()
	
	batch := &PodUpdateBatch{
		Operation: operation,
		Pod:       pod,
		OldPod:    oldPod,
		Timestamp: time.Now(),
	}
	
	o.batchProcessor.podUpdates = append(o.batchProcessor.podUpdates, batch)
	
	// Trigger flush if batch is full
	if len(o.batchProcessor.podUpdates) >= o.batchProcessor.maxBatchSize {
		select {
		case o.batchProcessor.flushChan <- struct{}{}:
		default:
		}
	}
}

// Connection pool operations

// GetPooledConnection gets a connection from the pool
func (o *PodGatewayOptimizer) GetPooledConnection(target string) (*PooledConnection, bool) {
	o.connectionPool.mu.Lock()
	defer o.connectionPool.mu.Unlock()
	
	if conn, exists := o.connectionPool.connections[target]; exists && !conn.InUse {
		// Check if connection is still valid
		if time.Since(conn.LastUsed) < o.connectionPool.idleTimeout {
			conn.InUse = true
			conn.UseCount++
			conn.LastUsed = time.Now()
			return conn, true
		} else {
			// Connection expired, remove it
			delete(o.connectionPool.connections, target)
		}
	}
	
	return nil, false
}

// ReturnPooledConnection returns a connection to the pool
func (o *PodGatewayOptimizer) ReturnPooledConnection(conn *PooledConnection) {
	o.connectionPool.mu.Lock()
	defer o.connectionPool.mu.Unlock()
	
	conn.InUse = false
	conn.LastUsed = time.Now()
}

// Private helper methods

func (o *PodGatewayOptimizer) initializeRateLimits() {
	operationLimits := map[string]*OperationLimit{
		"pod_introspection": {
			maxTokens:  50,
			tokens:     50,
			refillRate: 10,
			lastRefill: time.Now(),
		},
		"bpf_map_update": {
			maxTokens:  100,
			tokens:     100,
			refillRate: 20,
			lastRefill: time.Now(),
		},
		"health_check": {
			maxTokens:  200,
			tokens:     200,
			refillRate: 50,
			lastRefill: time.Now(),
		},
	}
	
	o.rateLimiter.operationLimits = operationLimits
}

func (o *PodGatewayOptimizer) cacheCleanupRoutine(ctx context.Context) {
	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()
	
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			o.cleanupExpiredEntries()
		}
	}
}

func (o *PodGatewayOptimizer) rateLimiterRefillRoutine(ctx context.Context) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			o.rateLimiter.mu.Lock()
			o.refillTokens()
			o.rateLimiter.mu.Unlock()
		}
	}
}

func (o *PodGatewayOptimizer) batchProcessorRoutine(ctx context.Context) {
	ticker := time.NewTicker(o.batchProcessor.flushInterval)
	defer ticker.Stop()
	
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			o.flushBatches()
		case <-o.batchProcessor.flushChan:
			o.flushBatches()
		}
	}
}

func (o *PodGatewayOptimizer) connectionPoolCleanupRoutine(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			o.cleanupIdleConnections()
		}
	}
}

func (o *PodGatewayOptimizer) isExpired(timestamp time.Time, ttl time.Duration) bool {
	return time.Since(timestamp) > ttl
}

func (o *PodGatewayOptimizer) hashLabels(labels map[string]string) uint64 {
	// Simple hash function for labels
	var hash uint64 = 5381
	for k, v := range labels {
		for _, c := range k + "=" + v {
			hash = ((hash << 5) + hash) + uint64(c)
		}
	}
	return hash
}

func (o *PodGatewayOptimizer) isVPNPod(pod *v1.Pod) bool {
	// Check for VPN-related labels or annotations
	vpnIndicators := []string{"vpn", "gluetun", "wireguard", "openvpn"}
	
	// Check pod name
	for _, indicator := range vpnIndicators {
		if contains(pod.Name, indicator) {
			return true
		}
	}
	
	// Check labels
	for key, value := range pod.Labels {
		for _, indicator := range vpnIndicators {
			if contains(key, indicator) || contains(value, indicator) {
				return true
			}
		}
	}
	
	return false
}

func (o *PodGatewayOptimizer) computePolicyMatch(pod *v1.Pod, policy *policyGatewayConfig) bool {
	// Implement actual policy matching logic
	// This is a simplified version
	return policy.podSelector.Matches(k8sLabels.Set(pod.Labels))
}

func (o *PodGatewayOptimizer) cachePolicyMatch(policyName, podKey string, result bool) {
	o.policyCache.mu.Lock()
	defer o.policyCache.mu.Unlock()
	
	if _, exists := o.policyCache.matchCache[policyName]; !exists {
		o.policyCache.matchCache[policyName] = make(map[string]bool)
	}
	
	o.policyCache.matchCache[policyName][podKey] = result
}

func (o *PodGatewayOptimizer) evictLRUPod() {
	if len(o.podCache.accessOrder) == 0 {
		return
	}
	
	// Remove least recently used pod
	lruKey := o.podCache.accessOrder[0]
	delete(o.podCache.pods, lruKey)
	o.podCache.accessOrder = o.podCache.accessOrder[1:]
}

func (o *PodGatewayOptimizer) updateAccessOrder(podKey string) {
	// Remove key if it exists
	for i, key := range o.podCache.accessOrder {
		if key == podKey {
			o.podCache.accessOrder = append(o.podCache.accessOrder[:i], o.podCache.accessOrder[i+1:]...)
			break
		}
	}
	
	// Add to end (most recent)
	o.podCache.accessOrder = append(o.podCache.accessOrder, podKey)
}

func (o *PodGatewayOptimizer) evictOldestInterface() {
	var oldestKey string
	var oldestTime time.Time
	
	for key, info := range o.interfaceCache.interfaces {
		if oldestKey == "" || info.LastScanned.Before(oldestTime) {
			oldestKey = key
			oldestTime = info.LastScanned
		}
	}
	
	if oldestKey != "" {
		delete(o.interfaceCache.interfaces, oldestKey)
	}
}

func (o *PodGatewayOptimizer) refillTokens() {
	now := time.Now()
	elapsed := now.Sub(o.rateLimiter.lastRefill).Seconds()
	
	// Refill global tokens
	tokensToAdd := int(elapsed * float64(o.rateLimiter.refillRate))
	o.rateLimiter.tokens = min(o.rateLimiter.maxTokens, o.rateLimiter.tokens + tokensToAdd)
	o.rateLimiter.lastRefill = now
	
	// Refill operation-specific tokens
	for _, limit := range o.rateLimiter.operationLimits {
		limitTokensToAdd := int(elapsed * float64(limit.refillRate))
		limit.tokens = min(limit.maxTokens, limit.tokens + limitTokensToAdd)
		limit.lastRefill = now
	}
}

func (o *PodGatewayOptimizer) cleanupExpiredEntries() {
	// Cleanup pod cache
	o.podCache.mu.Lock()
	for key, info := range o.podCache.pods {
		if o.isExpired(info.LastUpdated, o.podCache.ttl) {
			delete(o.podCache.pods, key)
		}
	}
	o.podCache.mu.Unlock()
	
	// Cleanup interface cache
	o.interfaceCache.mu.Lock()
	for key, info := range o.interfaceCache.interfaces {
		if o.isExpired(info.LastScanned, o.interfaceCache.ttl) {
			delete(o.interfaceCache.interfaces, key)
		}
	}
	o.interfaceCache.mu.Unlock()
	
	// Cleanup policy cache
	o.policyCache.mu.Lock()
	// Policy cache cleanup would be more complex, involving TTL per entry
	o.policyCache.mu.Unlock()
}

func (o *PodGatewayOptimizer) flushBatches() {
	o.batchProcessor.mu.Lock()
	defer o.batchProcessor.mu.Unlock()
	
	// Process pod update batches
	if len(o.batchProcessor.podUpdates) > 0 {
		o.logger.WithField("count", len(o.batchProcessor.podUpdates)).Debug("Processing pod update batch")
		// Process batched pod updates here
		o.batchProcessor.podUpdates = o.batchProcessor.podUpdates[:0]
	}
	
	// Process policy update batches
	if len(o.batchProcessor.policyUpdates) > 0 {
		o.logger.WithField("count", len(o.batchProcessor.policyUpdates)).Debug("Processing policy update batch")
		// Process batched policy updates here
		o.batchProcessor.policyUpdates = o.batchProcessor.policyUpdates[:0]
	}
	
	// Process BPF update batches
	if len(o.batchProcessor.bpfUpdates) > 0 {
		o.logger.WithField("count", len(o.batchProcessor.bpfUpdates)).Debug("Processing BPF update batch")
		// Process batched BPF updates here
		o.batchProcessor.bpfUpdates = o.batchProcessor.bpfUpdates[:0]
	}
}

func (o *PodGatewayOptimizer) cleanupIdleConnections() {
	o.connectionPool.mu.Lock()
	defer o.connectionPool.mu.Unlock()
	
	for target, conn := range o.connectionPool.connections {
		if !conn.InUse && time.Since(conn.LastUsed) > o.connectionPool.idleTimeout {
			delete(o.connectionPool.connections, target)
		}
	}
}

func contains(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || 
		(len(s) > len(substr) && 
		 (s[:len(substr)] == substr || s[len(s)-len(substr):] == substr ||
		  (len(substr) > 0 && func() bool {
			for i := 1; i < len(s)-len(substr)+1; i++ {
				if s[i:i+len(substr)] == substr {
					return true
				}
			}
			return false
		  }()))))
}