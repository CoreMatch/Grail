package client

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"Grail/internal/model"
)

// SubmitDelivery 提交交付版本（POST /v1/deliveries）。
// 201（新建）与 200（同一 delivery_id 的相同内容重试）都视为成功；
// 409（同一 delivery_id、不同内容）及其它状态码显式报错。
// 返回状态码与原站签发的签名信封（负载是交付清单，含服务端分配的 seq、issuer）；
// 信封是否可信由调用方用本地钉住的原站根公钥验签决定，缺签名一律显式报错。
func (c *Client) SubmitDelivery(ctx context.Context, req model.SubmitDeliveryRequest) (int, *model.Envelope, error) {
	data, err := json.Marshal(req)
	if err != nil {
		return 0, nil, err
	}
	headers := http.Header{}
	headers.Set("Content-Type", "application/json")
	resp, err := c.Do(ctx, http.MethodPost, "/v1/deliveries", nil, strings.NewReader(string(data)), headers)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return resp.StatusCode, nil, c.errorFromResponse(resp)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	var envelope model.Envelope
	if len(strings.TrimSpace(string(body))) > 0 {
		if err := json.Unmarshal(body, &envelope); err != nil {
			return resp.StatusCode, nil, fmt.Errorf("decode delivery receipt: %w", err)
		}
	}
	if len(envelope.Payload) == 0 || envelope.Signature.Alg == "" ||
		envelope.Signature.KeyID == "" || envelope.Signature.Value == "" {
		return resp.StatusCode, nil, fmt.Errorf("origin returned an unsigned delivery receipt for %s", req.DeliveryID)
	}
	return resp.StatusCode, &envelope, nil
}

// ListDeliveries 拉取交付版本列表（GET /v1/deliveries）。
func (c *Client) ListDeliveries(ctx context.Context, since string, limit int) (*model.DeliveryList, error) {
	q := url.Values{}
	if since != "" {
		q.Set("since", since)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	var out model.DeliveryList
	if err := c.GetJSON(ctx, "/v1/deliveries", q, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetDelivery 读取单个交付版本的签名信封（GET /v1/deliveries/{id}）。
// 响应缺签名或缺负载时显式报错。
func (c *Client) GetDelivery(ctx context.Context, deliveryID string) (*model.Envelope, error) {
	var env model.Envelope
	if err := c.GetJSON(ctx, "/v1/deliveries/"+url.PathEscape(deliveryID), nil, &env); err != nil {
		return nil, err
	}
	if len(env.Payload) == 0 || env.Signature.Alg == "" || env.Signature.KeyID == "" || env.Signature.Value == "" {
		return nil, fmt.Errorf("origin returned an unsigned delivery %s", deliveryID)
	}
	return &env, nil
}
