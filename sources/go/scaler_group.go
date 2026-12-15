package main

import (
	"context"
	"fmt"
	"reflect"
	"sort"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

// These fields match the group-aware scaler protocol in upstream PR #22.
// A missing or unstable snapshot is not the same as a group with zero lag.
type scalerGroupState struct {
	lag     int64
	members int
	stable  bool
}

type scalerPartition struct {
	topic     string
	partition int32
}

type scalerDescription struct {
	members    int
	assignment map[string]map[scalerPartition]bool
}

// Kafka can omit assignments during a rebalance. Preserve the member count
// and report groupStable=0 so the scaler holds both replicas and batch size.
// The caller compares before/after snapshots to avoid reporting a mixed
// rebalance view. This is a best-effort observation, not an atomic broker
// transaction; the scaler still guards rollout and replica membership.
func describeScalerGroup(ctx context.Context, admin *kgo.Client, group string) (*scalerDescription, error) {
	req := kmsg.NewPtrDescribeGroupsRequest()
	req.Groups = []string{group}
	resp, err := req.RequestWith(ctx, admin)
	if err != nil {
		return nil, err
	}
	if len(resp.Groups) != 1 || resp.Groups[0].Group != group {
		return nil, fmt.Errorf("missing consumer group description")
	}
	g := resp.Groups[0]
	if err := kerr.ErrorForCode(g.ErrorCode); err != nil {
		return nil, err
	}
	if g.State != "Stable" || len(g.Members) == 0 {
		return &scalerDescription{members: len(g.Members)}, nil
	}
	members := make(map[string]map[scalerPartition]bool, len(g.Members))
	for _, member := range g.Members {
		var assignment kmsg.ConsumerMemberAssignment
		if err := assignment.ReadFrom(member.MemberAssignment); err != nil {
			return nil, err
		}
		ps := make(map[scalerPartition]bool)
		for _, topic := range assignment.Topics {
			for _, partition := range topic.Partitions {
				ps[scalerPartition{topic.Topic, partition}] = true
			}
		}
		members[member.MemberID] = ps
	}
	return &scalerDescription{members: len(g.Members), assignment: members}, nil
}

func readScalerGroupState(ctx context.Context, admin *kgo.Client, group string, topics []string) (scalerGroupState, error) {
	var state scalerGroupState
	before, err := describeScalerGroup(ctx, admin, group)
	if err != nil {
		return state, err
	}

	// Validate the full partition set against topic metadata. Looking only
	// at assigned partitions can silently omit a newly created partition.
	meta := kmsg.NewPtrMetadataRequest()
	meta.AllowAutoTopicCreation = false
	wanted := make(map[string]bool)
	for _, topic := range topics {
		if !wanted[topic] {
			meta.Topics = append(meta.Topics, kmsg.MetadataRequestTopic{Topic: kmsg.StringPtr(topic)})
			wanted[topic] = true
		}
	}
	if len(wanted) == 0 {
		return state, fmt.Errorf("no input topics")
	}
	md, err := meta.RequestWith(ctx, admin)
	if err != nil {
		return state, err
	}
	partitions := make(map[scalerPartition]bool)
	seenTopics := make(map[string]bool)
	list := kmsg.NewPtrListOffsetsRequest()
	fetch := kmsg.NewPtrOffsetFetchRequest()
	fg := kmsg.NewOffsetFetchRequestGroup()
	fg.Group = group
	for _, t := range md.Topics {
		if t.Topic == nil || !wanted[*t.Topic] {
			continue
		}
		if err := kerr.ErrorForCode(t.ErrorCode); err != nil {
			return state, err
		}
		topic := *t.Topic
		seenTopics[topic] = true
		lt := kmsg.NewListOffsetsRequestTopic()
		lt.Topic = topic
		ft := kmsg.NewOffsetFetchRequestGroupTopic()
		ft.Topic = topic
		for _, p := range t.Partitions {
			if err := kerr.ErrorForCode(p.ErrorCode); err != nil {
				return state, err
			}
			partitions[scalerPartition{topic, p.Partition}] = true
			lp := kmsg.NewListOffsetsRequestTopicPartition()
			lp.Partition, lp.Timestamp = p.Partition, -1
			lt.Partitions = append(lt.Partitions, lp)
			ft.Partitions = append(ft.Partitions, p.Partition)
		}
		if len(ft.Partitions) == 0 {
			return state, fmt.Errorf("no partitions for input topic %s", topic)
		}
		sort.Slice(ft.Partitions, func(i, j int) bool { return ft.Partitions[i] < ft.Partitions[j] })
		list.Topics = append(list.Topics, lt)
		fg.Topics = append(fg.Topics, ft)
	}
	if len(seenTopics) != len(wanted) {
		return state, fmt.Errorf("incomplete input topic metadata")
	}
	if before.assignment != nil {
		assigned := make(map[scalerPartition]bool)
		for _, ps := range before.assignment {
			for p := range ps {
				if !partitions[p] || assigned[p] {
					return state, fmt.Errorf("inconsistent consumer group assignment")
				}
				assigned[p] = true
			}
		}
		if len(assigned) != len(partitions) {
			return state, fmt.Errorf("incomplete consumer group assignment")
		}
	}

	fetch.Groups = append(fetch.Groups, fg)
	committed, err := fetch.RequestWith(ctx, admin)
	if err != nil {
		return state, err
	}
	if len(committed.Groups) != 1 || committed.Groups[0].Group != group {
		return state, fmt.Errorf("missing committed offsets")
	}
	if err := kerr.ErrorForCode(committed.Groups[0].ErrorCode); err != nil {
		return state, err
	}
	positions := make(map[scalerPartition]int64)
	for _, t := range committed.Groups[0].Topics {
		for _, p := range t.Partitions {
			if err := kerr.ErrorForCode(p.ErrorCode); err != nil {
				return state, err
			}
			key := scalerPartition{t.Topic, p.Partition}
			if !partitions[key] || p.Offset < -1 {
				return state, fmt.Errorf("missing or unexpected committed offset")
			}
			positions[key] = p.Offset
		}
	}
	if len(positions) != len(partitions) {
		return state, fmt.Errorf("incomplete committed offsets")
	}

	ends, err := list.RequestWith(ctx, admin)
	if err != nil {
		return state, err
	}
	seen := make(map[scalerPartition]bool)
	for _, t := range ends.Topics {
		for _, p := range t.Partitions {
			if err := kerr.ErrorForCode(p.ErrorCode); err != nil {
				return scalerGroupState{}, err
			}
			key := scalerPartition{t.Topic, p.Partition}
			pos, ok := positions[key]
			if !ok || seen[key] || p.Offset < 0 {
				return scalerGroupState{}, fmt.Errorf("incomplete or unexpected end offset")
			}
			seen[key] = true
			// Kafka uses -1 for a partition with no commit. Match the Java
			// worker by skipping it and clamping negative lag per partition.
			if pos >= 0 {
				state.lag += max(int64(0), p.Offset-pos)
			}
		}
	}
	if len(seen) != len(partitions) {
		return scalerGroupState{}, fmt.Errorf("incomplete end offsets")
	}
	after, err := describeScalerGroup(ctx, admin, group)
	if err != nil {
		return scalerGroupState{}, err
	}
	state.members = after.members
	state.stable = before.assignment != nil && reflect.DeepEqual(before, after)
	return state, nil
}
