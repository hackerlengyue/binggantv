//
//  CircularBuffer.swift
//  KSPlayer
//
//  Created by kintan on 2018/3/9.
//

import Foundation
import os

/// 这个是单生产者，多消费者的阻塞队列和单生产者，多消费者的阻塞环形队列。并且环形队列还要有排序的能力。
/// 因为seek需要清空队列，所以导致他是多消费者。后续可以看下能不能改成单消费者的。
public class CircularBuffer<Item: ObjectQueueItem> {
    private struct Entry {
        let item: Item
        let segmentEpoch: UInt64
    }

    private var _buffer = ContiguousArray<Entry?>()
//    private let semaphore = DispatchSemaphore(value: 0)
    private let condition = NSCondition()
    private var headIndex = UInt(0)
    private var tailIndex = UInt(0)
    private let expanding: Bool
    private let sorted: Bool
    private let dropOldestWhenFull: Bool
    private var destroyed = false
    private var flushGeneration: UInt = 0
    private var waitingToPush = 0
    @inline(__always)
    private var _count: Int { Int(truncatingIfNeeded: tailIndex &- headIndex) }
    /// Snapshot of `_count` published under `countLock` every time `headIndex`/`tailIndex`
    /// change (always while `condition` is held). Readers on other threads never touch the
    /// raw indices, so a torn read can no longer produce a negative difference that traps
    /// when converted to `Int` on ARM64. A separate lightweight lock is used instead of
    /// `condition` so `count` stays safe to call from inside `pop(where:)` predicates.
    private let countLock: UnsafeMutablePointer<os_unfair_lock> = {
        let lock = UnsafeMutablePointer<os_unfair_lock>.allocate(capacity: 1)
        lock.initialize(to: os_unfair_lock())
        return lock
    }()

    private var publishedCount = 0
    public var count: Int {
        os_unfair_lock_lock(countLock)
        defer { os_unfair_lock_unlock(countLock) }
        return publishedCount
    }

    /// Must be called with `condition` held after any index mutation.
    @inline(__always)
    private func publishCountLocked() {
        let value = max(0, _count)
        os_unfair_lock_lock(countLock)
        publishedCount = value
        os_unfair_lock_unlock(countLock)
    }

    private var _fps: Float = 24
    public internal(set) var fps: Float {
        get {
            os_unfair_lock_lock(countLock)
            defer { os_unfair_lock_unlock(countLock) }
            return _fps
        }
        set {
            os_unfair_lock_lock(countLock)
            _fps = newValue
            os_unfair_lock_unlock(countLock)
        }
    }
    public private(set) var maxCount: Int

    /// Hard ceiling on the backing array, 0 for unbounded growth. When the buffer
    /// is full at this size, producers wait or evict according to the
    /// configured overflow policy.
    public let maxCapacity: Int
    private var mask: UInt
    public init(initialCapacity: Int = 256, sorted: Bool = false, expanding: Bool = true, maxCapacity: Int = 0, dropOldestWhenFull: Bool = false) {
        self.expanding = expanding
        self.sorted = sorted
        self.dropOldestWhenFull = dropOldestWhenFull
        let capacity = Self.roundedCapacity(initialCapacity)
        // The backing array uses a power-of-two mask and starts at capacity.
        self.maxCapacity = maxCapacity > 0 ? max(capacity, Self.roundedCapacity(maxCapacity)) : 0
        _buffer = ContiguousArray<Entry?>(repeating: nil, count: Int(capacity))
        maxCount = Int(capacity)
        mask = UInt(maxCount - 1)
        assert(_buffer.count == capacity)
    }

    private static func roundedCapacity(_ capacity: Int) -> Int {
        let largestPowerOfTwo = 1 << (Int.bitWidth - 2)
        return min(max(1, capacity), largestPowerOfTwo).nextPowerOf2()
    }

    /// True once growth would exceed `maxCapacity`.
    @inline(__always)
    private var isGrowthCapped: Bool {
        maxCapacity > 0 && maxCount >= maxCapacity
    }

    deinit {
        countLock.deinitialize(count: 1)
        countLock.deallocate()
    }

    public func push(_ value: Item) {
        push(value) { true }
    }

    func push(_ value: Item, segmentEpoch: UInt64 = 0, whileValid: () -> Bool) {
        condition.lock()
        defer { condition.unlock() }
        let generation = flushGeneration
        func isValid() -> Bool { flushGeneration == generation && whileValid() }
        waitForSpace(whileValid: isValid)
        guard !destroyed, isValid() else { return }
        if dropOldestWhenFull, _count >= maxCount {
            _buffer[Int(headIndex & mask)] = nil
            headIndex &+= 1
        }
        if _buffer[Int(tailIndex & mask)] != nil {
            assertionFailure("value is not nil of headIndex: \(headIndex),tailIndex: \(tailIndex), bufferCount: \(_buffer.count), mask: \(mask)")
        }
        _buffer[Int(tailIndex & mask)] = Entry(item: value, segmentEpoch: segmentEpoch)
        if sorted {
            // 不用sort进行排序，这个比较高效
            let sortKey = (segmentEpoch, value.timestamp)
            var index = tailIndex
            while index > headIndex {
                guard let entry = _buffer[Int((index - 1) & mask)] else {
                    assertionFailure("value is nil of index: \((index - 1) & mask) headIndex: \(headIndex),tailIndex: \(tailIndex), bufferCount: \(_buffer.count),  mask: \(mask)")
                    break
                }
                if (entry.segmentEpoch, entry.item.timestamp) <= sortKey {
                    break
                }
                _buffer.swapAt(Int((index - 1) & mask), Int(index & mask))
                index -= 1
            }
        }
        tailIndex &+= 1
        publishCountLocked()
        if _count == 1 {
            condition.broadcast()
        }
        if _count >= maxCount, expanding, !isGrowthCapped {
            _doubleCapacity()
        } else if !expanding {
            // Frame queues pace the decoder as soon as the last slot is filled.
            waitForSpace(whileValid: isValid)
        }
    }

    private func waitForSpace(whileValid: () -> Bool) {
        guard !dropOldestWhenFull, !expanding || isGrowthCapped, _count >= maxCount else { return }
        waitingToPush += 1
        defer { waitingToPush -= 1 }
        while !destroyed && _count >= maxCount && whileValid() {
            condition.wait()
        }
    }

    public func peek() -> Item? {
        condition.lock()
        defer { condition.unlock() }
        if destroyed || headIndex == tailIndex {
            return nil
        }
        return _buffer[Int(headIndex & mask)]?.item
    }

    public func pop(wait: Bool = false, where predicate: ((Item, Int) -> Bool)? = nil) -> Item? {
        pop(waitWhile: { wait }) { item, count in
            predicate?(item, count) ?? true
        }
    }

    // Check the caller's wait condition under the same lock used by wake().
    // A wake before pop is safe because the condition is checked before sleeping.
    func pop(waitWhile shouldWait: () -> Bool, where predicate: (Item, Int) -> Bool = { _, _ in true }) -> Item? {
        condition.lock()
        defer { condition.unlock() }
        if destroyed {
            return nil
        }
        if headIndex == tailIndex {
            guard shouldWait() else { return nil }
            condition.wait()
            guard !destroyed, headIndex != tailIndex else { return nil }
        }
        let index = Int(headIndex & mask)
        guard let item = _buffer[index]?.item else {
            assertionFailure("value is nil of index: \(index) headIndex: \(headIndex),tailIndex: \(tailIndex), bufferCount: \(_buffer.count), mask: \(mask)")
            return nil
        }
        if !predicate(item, _count) {
            return nil
        } else {
            headIndex &+= 1
            _buffer[index] = nil
            publishCountLocked()
            if waitingToPush > 0 && _count < maxCount {
                condition.broadcast()
            }
            return item
        }
    }

    public func search(where predicate: (Item) -> Bool) -> [Item] {
        condition.lock()
        defer { condition.unlock() }
        var newHead = headIndex
        var result = [Item]()
        for i in headIndex ..< tailIndex {
            if let item = _buffer[Int(i & mask)]?.item {
                if predicate(item) {
                    result.append(item)
                    newHead = i + 1
                }
            } else {
                assertionFailure("value is nil of index: \(i) headIndex: \(headIndex), tailIndex: \(tailIndex), bufferCount: \(_buffer.count), mask: \(mask)")
                break
            }
        }
        // Searching consumes through the last match, including older cues.
        for i in headIndex ..< newHead {
            _buffer[Int(i & mask)] = nil
        }
        headIndex = newHead
        publishCountLocked()
        if waitingToPush > 0 && _count < maxCount {
            condition.broadcast()
        }
        return result
    }

    /// Removes every queued item matching `predicate`, keeping the remaining
    /// items in their original (and, for sorted buffers, sort) order.
    public func removeAll(where predicate: (Item) -> Bool) {
        condition.lock()
        defer { condition.unlock() }
        guard !destroyed, headIndex != tailIndex else { return }
        var kept = [Entry]()
        var removed = false
        for i in headIndex ..< tailIndex {
            guard let entry = _buffer[Int(i & mask)] else { continue }
            if predicate(entry.item) {
                removed = true
            } else {
                kept.append(entry)
            }
        }
        guard removed else { return }
        for i in headIndex ..< tailIndex {
            _buffer[Int(i & mask)] = nil
        }
        for (offset, item) in kept.enumerated() {
            // The buffer is power-of-two sized, so rewriting from 0 needs no
            // mask and keeps the sorted order intact.
            _buffer[offset] = item
        }
        headIndex = 0
        tailIndex = UInt(kept.count)
        publishCountLocked()
        // Removing only frees space; wake producers waiting at the ceiling.
        if waitingToPush > 0 {
            condition.broadcast()
        }
    }

    public func flush() {
        condition.lock()
        defer { condition.unlock() }
        flushLocked()
    }

    public func wake() {
        condition.lock()
        condition.broadcast()
        condition.unlock()
    }

    public func shutdown() {
        condition.lock()
        defer { condition.unlock() }
        destroyed = true
        flushLocked()
    }

    private func flushLocked() {
        flushGeneration &+= 1
        headIndex = 0
        tailIndex = 0
        publishCountLocked()
        _buffer.removeAll(keepingCapacity: !destroyed)
        _buffer.append(contentsOf: ContiguousArray<Entry?>(repeating: nil, count: destroyed ? 1 : maxCount))
        condition.broadcast()
    }

    private func _doubleCapacity() {
        var newBacking: ContiguousArray<Entry?> = []
        let newCapacity = maxCount << 1 // Double the storage.
        precondition(newCapacity > 0, "Can't double capacity of \(_buffer.count)")
        assert(newCapacity % 2 == 0)
        newBacking.reserveCapacity(newCapacity)
        let head = Int(headIndex & mask)
        newBacking.append(contentsOf: _buffer[head ..< maxCount])
        if head > 0 {
            newBacking.append(contentsOf: _buffer[0 ..< head])
        }
        let repeatitionCount = newCapacity &- newBacking.count
        newBacking.append(contentsOf: repeatElement(nil, count: repeatitionCount))
        headIndex = 0
        tailIndex = UInt(newBacking.count &- repeatitionCount)
        _buffer = newBacking
        maxCount = newCapacity
        mask = UInt(maxCount - 1)
        publishCountLocked()
    }
}

extension FixedWidthInteger {
    /// Returns the next power of two.
    @inline(__always)
    func nextPowerOf2() -> Self {
        guard self != 0 else {
            return 1
        }
        return 1 << (Self.bitWidth - (self - 1).leadingZeroBitCount)
    }
}
