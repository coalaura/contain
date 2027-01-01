// End-to-end test. A successful vkEnumeratePhysicalDevices alone does not
// exercise nonzero Vulkan memory blobs or GPU-to-guest visibility.
#include <stdint.h>
#include <stdio.h>
#include <vulkan/vulkan.h>

#define CHECK(call) do { VkResult r = (call); if (r != VK_SUCCESS) { \
    fprintf(stderr, "%s failed (%d)\n", #call, r); return 1; } } while (0)

int main(void) {
    VkInstance instance;
    VkInstanceCreateInfo ci = { .sType = VK_STRUCTURE_TYPE_INSTANCE_CREATE_INFO };
    CHECK(vkCreateInstance(&ci, NULL, &instance));
    VkPhysicalDevice gpu[16];
    uint32_t count = 16;
    CHECK(vkEnumeratePhysicalDevices(instance, &count, gpu));
    if (!count) { fputs("No Vulkan GPU\n", stderr); return 1; }
    VkPhysicalDeviceProperties props;
    vkGetPhysicalDeviceProperties(gpu[0], &props);
    printf("Vulkan device: %s\n", props.deviceName);
    if (props.deviceType == VK_PHYSICAL_DEVICE_TYPE_CPU) return 1;

    VkQueueFamilyProperties families[64];
    count = 64;
    vkGetPhysicalDeviceQueueFamilyProperties(gpu[0], &count, families);
    uint32_t q = 0;
    while (q < count && !(families[q].queueFlags & (VK_QUEUE_GRAPHICS_BIT | VK_QUEUE_COMPUTE_BIT))) q++;
    if (q == count) { fputs("No graphics/compute queue\n", stderr); return 1; }
    float priority = 1;
    VkDeviceQueueCreateInfo queueInfo = { .sType = VK_STRUCTURE_TYPE_DEVICE_QUEUE_CREATE_INFO,
        .queueFamilyIndex = q, .queueCount = 1, .pQueuePriorities = &priority };
    VkDeviceCreateInfo deviceInfo = { .sType = VK_STRUCTURE_TYPE_DEVICE_CREATE_INFO,
        .queueCreateInfoCount = 1, .pQueueCreateInfos = &queueInfo };
    VkDevice device;
    CHECK(vkCreateDevice(gpu[0], &deviceInfo, NULL, &device));
    VkQueue queue;
    vkGetDeviceQueue(device, q, 0, &queue);

    const uint32_t size = 2 << 20;
    VkBufferCreateInfo bufferInfo = { .sType = VK_STRUCTURE_TYPE_BUFFER_CREATE_INFO,
        .size = size, .usage = VK_BUFFER_USAGE_TRANSFER_DST_BIT };
    VkBuffer buffer;
    CHECK(vkCreateBuffer(device, &bufferInfo, NULL, &buffer));
    VkMemoryRequirements req;
    vkGetBufferMemoryRequirements(device, buffer, &req);
    VkPhysicalDeviceMemoryProperties mem;
    vkGetPhysicalDeviceMemoryProperties(gpu[0], &mem);
    uint32_t i = 0;
    while (i < mem.memoryTypeCount && (!(req.memoryTypeBits & (1u << i)) ||
           !(mem.memoryTypes[i].propertyFlags & VK_MEMORY_PROPERTY_HOST_VISIBLE_BIT))) i++;
    if (i == mem.memoryTypeCount) { fputs("No host-visible memory\n", stderr); return 1; }
    VkMemoryAllocateInfo alloc = { .sType = VK_STRUCTURE_TYPE_MEMORY_ALLOCATE_INFO,
        .allocationSize = req.size, .memoryTypeIndex = i };
    VkDeviceMemory memory;
    CHECK(vkAllocateMemory(device, &alloc, NULL, &memory));
    CHECK(vkBindBufferMemory(device, buffer, memory, 0));
    void *view;
    CHECK(vkMapMemory(device, memory, 0, VK_WHOLE_SIZE, 0, &view));

    VkCommandPoolCreateInfo poolInfo = { .sType = VK_STRUCTURE_TYPE_COMMAND_POOL_CREATE_INFO, .queueFamilyIndex = q };
    VkCommandPool pool;
    CHECK(vkCreateCommandPool(device, &poolInfo, NULL, &pool));
    VkCommandBufferAllocateInfo cmdInfo = { .sType = VK_STRUCTURE_TYPE_COMMAND_BUFFER_ALLOCATE_INFO,
        .commandPool = pool, .commandBufferCount = 1 };
    VkCommandBuffer cmd;
    CHECK(vkAllocateCommandBuffers(device, &cmdInfo, &cmd));
    VkCommandBufferBeginInfo begin = { .sType = VK_STRUCTURE_TYPE_COMMAND_BUFFER_BEGIN_INFO };
    CHECK(vkBeginCommandBuffer(cmd, &begin));
    const uint32_t pattern = 0xa581b2c3;
    vkCmdFillBuffer(cmd, buffer, 0, size, pattern);
    VkMemoryBarrier barrier = { .sType = VK_STRUCTURE_TYPE_MEMORY_BARRIER,
        .srcAccessMask = VK_ACCESS_TRANSFER_WRITE_BIT, .dstAccessMask = VK_ACCESS_HOST_READ_BIT };
    vkCmdPipelineBarrier(cmd, VK_PIPELINE_STAGE_TRANSFER_BIT, VK_PIPELINE_STAGE_HOST_BIT,
                         0, 1, &barrier, 0, NULL, 0, NULL);
    CHECK(vkEndCommandBuffer(cmd));
    VkSubmitInfo submit = { .sType = VK_STRUCTURE_TYPE_SUBMIT_INFO,
        .commandBufferCount = 1, .pCommandBuffers = &cmd };
    VkFenceCreateInfo fenceInfo = { .sType = VK_STRUCTURE_TYPE_FENCE_CREATE_INFO };
    VkFence fence;
    CHECK(vkCreateFence(device, &fenceInfo, NULL, &fence));
    CHECK(vkQueueSubmit(queue, 1, &submit, fence));
    CHECK(vkWaitForFences(device, 1, &fence, VK_TRUE, 15000000000ULL));
    VkMappedMemoryRange range = { .sType = VK_STRUCTURE_TYPE_MAPPED_MEMORY_RANGE, .memory = memory, .size = VK_WHOLE_SIZE };
    CHECK(vkInvalidateMappedMemoryRanges(device, 1, &range));
    for (i = 0; i < size / 4; i++) {
        if (((uint32_t *)view)[i] != pattern) {
            fprintf(stderr, "Mismatch at byte %u\n", i * 4);
            return 1;
        }
    }
    vkDestroyFence(device, fence, NULL);
    vkDestroyCommandPool(device, pool, NULL);
    vkUnmapMemory(device, memory);
    vkDestroyBuffer(device, buffer, NULL);
    vkFreeMemory(device, memory, NULL);
    vkDestroyDevice(device, NULL);
    vkDestroyInstance(instance, NULL);
    puts("PASS: GPU fill matched all 2097152 bytes");
    return 0;
}
