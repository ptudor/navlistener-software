// Permissions for collector uploads. A set bit withholds a category.
// Zero preserves the original feed for already provisioned observers.
#ifndef NVF_SHARING_H
#define NVF_SHARING_H

enum {
    WITHHOLD_POSITION = 1u << 0,
    WITHHOLD_GEOMETRY = 1u << 1,
    WITHHOLD_RESIDUALS = 1u << 2,
    WITHHOLD_PSEUDORANGE = 1u << 3,
    WITHHOLD_PHASE = 1u << 4,
    WITHHOLD_CN0 = 1u << 5,
    WITHHOLD_ENVIRONMENT = 1u << 6,
    WITHHOLD_ALL = 0x7f,
    SHARING_DEFAULT = 0, // first setup only
    SHARING_LIMITED = WITHHOLD_POSITION | WITHHOLD_PSEUDORANGE | WITHHOLD_PHASE,
};

#endif
